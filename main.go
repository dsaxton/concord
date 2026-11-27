// Command concord is a minimal full-text search tool for local files.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/dsaxton/concord/internal/index"
)

// command is a concord subcommand.
type command struct {
	name    string
	args    string // argument synopsis after the flags
	summary string
	help    string // shown after the usage line, before the flags
	after   string // shown after the flags
	// flags defines the command's flags on fs and returns the function that runs it.
	flags func(fs *flag.FlagSet) (run func(db string) error)
}

var commands = []*command{indexCmd, searchCmd, statsCmd, forgetCmd}

const mainHelp = `concord indexes the text of local documents so they can be searched quickly.

Usage:
  concord [-db path] <command> [flags] [args]

Commands:
%s  help      show help for a command or topic
  version   print the version

Topics:
  formats   supported file types and the external tools they need

Examples:
  concord index ~/Documents ~/notes       build or refresh the index
  concord search quarterly revenue        files containing both words
  concord search 'budg*'                  words starting with "budg"
  concord search -raw '"exact phrase"'    FTS5 query syntax
  concord stats -failed                   files whose text could not be read

Global flags:
  -db path    index database (default %s)
              $CONCORD_DB sets the default; otherwise $XDG_DATA_HOME/concord/index.db
  -version    print the version

Run 'concord help <command>' for details on a command.
`

var indexCmd = &command{
	name:    "index",
	args:    "path...",
	summary: "add new and changed files under one or more paths",
	help: `Index the documents under each path. A path may be a file or a directory, which
is searched recursively.

The first run extracts the text of every supported file. Later runs are
incremental:
  - files whose size or modification time changed are extracted again
  - indexed files under the given paths that no longer exist are removed
  - indexed files outside the given paths are left alone, so different paths
    can be refreshed on different schedules
  - files skipped on this run (hidden, larger than -max-size, or in a directory
    that cannot be read) keep what was indexed for them before
  - a file moved or renamed along with its folder keeps its indexed text instead
    of being extracted again: a new file is taken to be an indexed file that no
    longer exists, anywhere in the index, if its name, size and modification
    time are the same. Use 'concord forget' for the old path of a folder that
    was moved outside the paths you index.

File types are identified by content, not only by extension; see
'concord help formats'. Documents inside archives and emails are indexed with
the file that holds them, and re-indexed when it changes. A document whose text
cannot be extracted is still found by its name, and is not retried until its
file changes or -retry is given (for example after installing a missing tool).
'concord stats -failed' lists such documents.

PDF pages without text, such as scans, are read with OCR when -ocr is given.
OCR takes several seconds a page, so without -ocr such a PDF is indexed with the
text it has and counted as failed, and 'concord index -ocr -retry' reads it
later. Up to 200 pages of one PDF are read, and words the OCR is unsure of
(handwriting, photos) are left out. Needs pdftoppm and tesseract.

Symbolic links are not followed. Ctrl-C stops the run, keeping the files indexed
so far and removing nothing.
`,
	after: `Examples:
  concord index ~/Documents
  concord index -hidden -max-size 500 ~/notes
  concord index -retry ~/Documents        after installing pdftotext
  concord index -ocr -retry ~/Documents   read scanned PDFs
`,
	flags: func(fs *flag.FlagSet) func(db string) error {
		hidden := fs.Bool("hidden", false, "include hidden (dot) files and directories")
		maxMB := fs.Int64("max-size", 100, "skip files larger than this many `MB`; 0 means no limit")
		retry := fs.Bool("retry", false, "extract again unchanged files that failed before")
		ocr := fs.Bool("ocr", false, "read PDF pages that have no text, such as scans, with OCR")
		workers := fs.Int("j", 0, "extract `N` files at a time (default one per CPU)")
		verbose := fs.Bool("v", false, "print each file as it is indexed")
		return func(db string) error {
			if fs.NArg() == 0 {
				return usageError("no paths given")
			}
			if *maxMB < 0 || *maxMB > math.MaxInt64>>20 {
				return usageError("-max-size must be between 0 and " + strconv.FormatInt(math.MaxInt64>>20, 10))
			}
			ix, err := index.Open(db)
			if err != nil {
				return err
			}
			defer ix.Close()
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			res, err := ix.Update(ctx, fs.Args(), index.Options{
				Hidden:  *hidden,
				MaxSize: *maxMB << 20,
				Retry:   *retry,
				OCR:     *ocr,
				Workers: *workers,
				Log:     os.Stderr,
				Verbose: *verbose,
			})
			fmt.Printf("%d indexed, %d moved, %d unchanged, %d removed, %d failed\n",
				res.Indexed, res.Moved, res.Unchanged, res.Removed, res.Failed)
			return err
		}
	},
}

var searchCmd = &command{
	name:    "search",
	args:    "query...",
	summary: "list indexed files matching a query",
	help: `Print the documents matching the query, best match first, each followed by a
snippet of text around the matched words. Matches are highlighted when the output
is a terminal. A document inside an archive or email is shown after the file
holding it, separated by "!/": reports.zip!/2024/q3.docx.

Queries:
  quarterly revenue     files containing both words, anywhere in the file
  budg*                 words starting with "budg"

Case and accents are ignored, and words match other forms of the same word:
"running" finds "run" and "runs". Punctuation separates words, so "e-mail"
matches "e" followed by "mail". File names are searched too, and a match in the
name ranks above a match in the text.

With -raw, the query uses SQLite FTS5 syntax. Quote it for your shell:
  "exact phrase"          the words next to each other, in order
  alpha OR beta           either word
  alpha NOT beta          the first word but not the second
  NEAR(alpha beta, 5)     both words within 5 words of each other
  name:report             only in file names (body:report for only the text)
  (alpha OR beta) AND x   grouping; AND is implied only between plain words
  budg*                   prefix match
`,
	after: `Examples:
  concord search invoice 2024
  concord search -n 5 'kube*'
  concord search -raw '"annual report" NOT draft'
`,
	flags: func(fs *flag.FlagSet) func(db string) error {
		limit := fs.Int("n", 20, "show at most `N` results")
		raw := fs.Bool("raw", false, "read the query as SQLite FTS5 query syntax")
		return func(db string) error {
			q := strings.Join(fs.Args(), " ")
			if !*raw {
				q = index.Query(q)
			}
			if strings.TrimSpace(q) == "" {
				return usageError("no query given")
			}
			if *limit < 1 {
				return usageError("-n must be at least 1")
			}
			ix, err := index.Open(db)
			if err != nil {
				return err
			}
			defer ix.Close()
			open, close := "", ""
			if isTerminal(os.Stdout) {
				open, close = "\x1b[1m", "\x1b[0m"
			}
			hits, err := ix.Search(q, *limit, open, close)
			if err != nil {
				if *raw {
					msg := strings.TrimPrefix(err.Error(), "SQL logic error: ")
					return fmt.Errorf("invalid query: %s\nSee 'concord help search' for the query syntax.", msg)
				}
				return err
			}
			for _, h := range hits {
				fmt.Println(h.Location())
				if s := strings.Join(strings.Fields(h.Snippet), " "); s != "" {
					fmt.Println("    " + s)
				}
			}
			return nil
		}
	},
}

var statsCmd = &command{
	name:    "stats",
	summary: "show the index location and size, and files that could not be read",
	help: `Print the path of the index database, how many files it holds (and documents
inside archives and emails), and how many documents could not have their text
extracted. Such documents are still found by name.
`,
	after: `A failure caused by a missing tool (for example "pdftotext is not installed")
is fixed by installing it and running 'concord index -retry', and a PDF with
pages that have no text by running 'concord index -ocr -retry'.
`,
	flags: func(fs *flag.FlagSet) func(db string) error {
		failed := fs.Bool("failed", false, "also list each failed document with its error")
		return func(db string) error {
			if fs.NArg() > 0 {
				return usageError("unexpected arguments: " + strings.Join(fs.Args(), " "))
			}
			ix, err := index.Open(db)
			if err != nil {
				return err
			}
			defer ix.Close()
			st, err := ix.Stats()
			if err != nil {
				return err
			}
			fmt.Printf("%s\n%d files indexed", db, st.Files)
			if inside := st.Docs - st.Files; inside > 0 {
				fmt.Printf(", plus %d documents inside archives and emails", inside)
			}
			fmt.Printf("\n%d failed\n", len(st.Failures))
			if *failed {
				for _, f := range st.Failures {
					fmt.Printf("%s: %s\n", f.Location(), f.Error)
				}
			}
			return nil
		}
	},
}

var forgetCmd = &command{
	name:    "forget",
	args:    "path...",
	summary: "remove a file or folder from the index",
	help: `Remove everything indexed at or below each path, whether or not it still
exists: a folder that was deleted or moved outside the paths you index, or one
you no longer want to search. The files themselves are not touched.
`,
	after: `Examples:
  concord forget ~/old-notes
  concord forget /media/usb/archive       a drive that is no longer used
`,
	flags: func(fs *flag.FlagSet) func(db string) error {
		return func(db string) error {
			if fs.NArg() == 0 {
				return usageError("no paths given")
			}
			ix, err := index.Open(db)
			if err != nil {
				return err
			}
			defer ix.Close()
			n, err := ix.Forget(fs.Args())
			if err != nil {
				return err
			}
			fmt.Printf("%d removed\n", n)
			return nil
		}
	},
}

// tools are the external programs some formats need, with the package providing them.
var tools = []struct{ name, formats, pkg string }{
	{"pdftotext", "PDF", "poppler-utils"},
	{"antiword", "Word 97-2003 (.doc)", "antiword"},
	{"xls2csv", "Excel 97-2003 (.xls)", "catdoc"},
	{"catppt", "PowerPoint 97-2003 (.ppt)", "catdoc"},
	{"pdftoppm", "scanned PDFs (index -ocr)", "poppler-utils"},
	{"tesseract", "scanned PDFs (index -ocr)", "tesseract-ocr"},
}

const formatsHelp = `Supported formats:
  Plain text      any text file: notes, source code, CSV, JSON, logs, ...
                  (UTF-8, UTF-16 with a byte order mark, or Latin-1)
  HTML            .html .htm .xhtml
  Word            .docx .docm      body, headers, footers, footnotes
  Excel           .xlsx .xlsm      every sheet, one row per line
  PowerPoint      .pptx .pptm      slides and speaker notes
  OpenDocument    .odt .ods .odp
  EPUB            .epub
  RTF             .rtf
  Email           .eml and extensionless messages (Maildir); headers, text
                  and HTML parts, and attached messages
  PDF             .pdf             needs pdftotext; pages without text, such
                                   as scans, are read with index -ocr
  Legacy Office   .doc .xls .ppt   need antiword, xls2csv, catppt

Containers:
  Archives        .zip .tar        each supported file inside is indexed
  Compression     .gz .bz2         undone first: .tar.gz, .tgz, .pdf.gz, ...
  Email           attachments are indexed like files in an archive

A document inside a container is shown as container!/path/inside, and nested
containers are followed (an attachment in an email in a zip). An archive's own
text is the list of its file names, so files that cannot be read are still found
by name. Hidden files and __MACOSX folders in archives are ignored. Limits per
file: 5 levels of nesting, 10,000 members, 64 MiB per member, 1 GiB in total,
100,000 entries listed, 4 GiB decompressed from one gzip or bzip2 stream, 1 GiB
of text from all its documents.

File types are identified by content first, so misnamed files and files without
an extension are handled. The extension decides only when the content does not,
and a binary file is never read as text because of its extension. Files that
match no format are indexed as plain text if they look like text and skipped
otherwise. Mailboxes (mbox), 7z, rar and xz files, and image files are not
supported.
At most 64 MiB of text is indexed per document.

External tools:
`

func main() {
	os.Exit(run(os.Args[1:]))
}

// usageError is a mistake in how a command was invoked.
type usageError string

func (e usageError) Error() string { return string(e) }

func run(args []string) int {
	global := flag.NewFlagSet("concord", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	db := global.String("db", defaultDB(), "")
	version := global.Bool("version", false, "")
	if err := global.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printMain(os.Stdout, *db)
			return 0
		}
		return fail("", err)
	}
	if *version {
		printVersion()
		return 0
	}
	if global.NArg() == 0 {
		printMain(os.Stderr, *db)
		return 2
	}
	name, args := global.Arg(0), global.Args()[1:]
	switch name {
	case "help":
		return help(args, *db)
	case "version":
		printVersion()
		return 0
	}
	cmd := find(name)
	if cmd == nil {
		return fail("", fmt.Errorf("unknown command %q", name))
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	runCmd := cmd.flags(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printCommand(os.Stdout, cmd)
			return 0
		}
		return fail(name, usageError(err.Error()))
	}
	if err := runCmd(*db); err != nil {
		return fail(name, err)
	}
	return 0
}

// fail reports err for the named command and returns the exit status: 2 for usage
// mistakes, which also point to the relevant help, and 1 otherwise.
func fail(name string, err error) int {
	prefix := "concord"
	if name != "" {
		prefix += " " + name
	}
	fmt.Fprintf(os.Stderr, "%s: %v\n", prefix, err)
	var ue usageError
	if name == "" || errors.As(err, &ue) {
		topic := "concord help"
		if name != "" && name != "help" {
			topic += " " + name
		}
		fmt.Fprintf(os.Stderr, "Run '%s' for usage.\n", topic)
		return 2
	}
	return 1
}

func help(args []string, db string) int {
	if len(args) == 0 {
		printMain(os.Stdout, db)
		return 0
	}
	if len(args) > 1 {
		return fail("help", usageError("expected one command or topic"))
	}
	switch args[0] {
	case "formats":
		printFormats(os.Stdout)
		return 0
	case "help":
		printMain(os.Stdout, db)
		return 0
	case "version":
		fmt.Println("Usage: concord version\n\nPrint the version of concord.")
		return 0
	}
	cmd := find(args[0])
	if cmd == nil {
		return fail("help", usageError(fmt.Sprintf("unknown command or topic %q", args[0])))
	}
	printCommand(os.Stdout, cmd)
	return 0
}

func find(name string) *command {
	for _, c := range commands {
		if c.name == name {
			return c
		}
	}
	return nil
}

func printMain(w io.Writer, db string) {
	var list strings.Builder
	for _, c := range commands {
		fmt.Fprintf(&list, "  %-9s %s\n", c.name, c.summary)
	}
	fmt.Fprintf(w, mainHelp, list.String(), db)
}

func printCommand(w io.Writer, cmd *command) {
	synopsis := "concord [-db path] " + cmd.name + " [flags]"
	if cmd.args != "" {
		synopsis += " " + cmd.args
	}
	fmt.Fprintf(w, "Usage: %s\n\n%s\nFlags:\n", synopsis, cmd.help)
	fs := flag.NewFlagSet(cmd.name, flag.ContinueOnError)
	cmd.flags(fs)
	fs.SetOutput(w)
	fs.PrintDefaults()
	fmt.Fprintln(w, "  -db path\n    \tindex database (see 'concord help')")
	if cmd.after != "" {
		fmt.Fprintf(w, "\n%s", cmd.after)
	}
}

func printFormats(w io.Writer) {
	fmt.Fprint(w, formatsHelp)
	for _, t := range tools {
		status := "installed"
		if _, err := exec.LookPath(t.name); err != nil {
			status = "not found; install the " + t.pkg + " package"
		}
		fmt.Fprintf(w, "  %-10s %-26s %s\n", t.name, t.formats, status)
	}
}

func printVersion() {
	v := "(devel)"
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		v = bi.Main.Version
	}
	fmt.Println("concord", v)
}

func defaultDB() string {
	if p := os.Getenv("CONCORD_DB"); p != "" {
		return p
	}
	dir := os.Getenv("XDG_DATA_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(dir, "concord", "index.db")
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

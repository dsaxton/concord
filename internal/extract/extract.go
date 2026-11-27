// Package extract turns documents of various formats into plain text for indexing.
package extract

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// maxText caps how many bytes of text are read from a single file, archive entry or
// external tool.
const maxText = 64 << 20

// Doc is the extracted text of a file, or of one document inside it.
type Doc struct {
	// Member locates the document inside the file: "" for the file itself, otherwise the
	// member's path, with the levels of nested members joined by MemberSep.
	Member string
	Text   string
	Err    error
}

// MemberSep separates a file from a member inside it, and nested members from each
// other: "a.zip!/docs/b.tar!/c.txt".
const MemberSep = "!/"

// Options controls extraction.
type Options struct {
	OCR bool // read PDF pages that have no text, such as scans, with OCR
}

// Extract returns the documents in the file at path. The first is always the file itself
// (Member ""). Archives (zip, tar) and email messages also yield one document per
// member or attachment of a supported type, recursively, and gzip and bzip2 compression
// is undone transparently. The text of an archive is the list of its members' names.
func Extract(ctx context.Context, path string, opt Options) []Doc {
	x := &extraction{ctx: ctx, opt: opt, used: map[string]bool{}}
	x.extract(fileInput(path), "", 0)
	if len(x.docs) == 0 || x.docs[0].Member != "" {
		x.docs = append([]Doc{{}}, x.docs...)
	}
	return x.docs
}

// leaf extracts the text of a single document.
type leaf func(ctx context.Context, in *input, opt Options) (string, error)

// format says how one of the formats Detect reports is handled.
type format struct {
	leaf      leaf // extracts the text; nil for containers
	container bool // holds other documents
	textOnly  bool // the extension is trusted only for content that is text
	zipDoc    bool // a document stored as a zip file
}

// formats maps each format Detect reports to how it is handled.
var formats = map[string]format{
	".txt":   {leaf: builtin(textDoc), textOnly: true},
	".html":  {leaf: builtin(htmlDoc), textOnly: true},
	".htm":   {leaf: builtin(htmlDoc), textOnly: true},
	".xhtml": {leaf: builtin(htmlDoc), textOnly: true},
	".rtf":   {leaf: builtin(rtfDoc), textOnly: true},
	".docx":  {leaf: builtin(docx), zipDoc: true},
	".docm":  {leaf: builtin(docx), zipDoc: true},
	".xlsx":  {leaf: builtin(xlsx), zipDoc: true},
	".xlsm":  {leaf: builtin(xlsx), zipDoc: true},
	".pptx":  {leaf: builtin(pptx), zipDoc: true},
	".pptm":  {leaf: builtin(pptx), zipDoc: true},
	".odt":   {leaf: builtin(odf), zipDoc: true},
	".ods":   {leaf: builtin(odf), zipDoc: true},
	".odp":   {leaf: builtin(odf), zipDoc: true},
	".epub":  {leaf: builtin(epub), zipDoc: true},
	".pdf":   {leaf: pdf},
	".doc":   {leaf: command("antiword", "-w", "0", "{}")},
	".xls":   {leaf: command("xls2csv", "-q", "0", "{}")},
	".ppt":   {leaf: command("catppt", "{}")},
	".zip":   {container: true},
	".tar":   {container: true},
	".gz":    {container: true},
	".bz2":   {container: true},
	".eml":   {container: true, textOnly: true},
}

// builtin adapts an extractor that runs in-process and finishes quickly, so it does not
// need to watch for cancellation.
func builtin(f func(in *input) (string, error)) leaf {
	return func(_ context.Context, in *input, _ Options) (string, error) { return f(in) }
}

func textDoc(in *input) (string, error) {
	b, err := in.readAll()
	return decode(b), err
}

// readCapped reads up to maxText bytes from r. If the cap cuts a UTF-8 sequence short,
// the partial sequence is dropped so the rest still decodes as UTF-8.
func readCapped(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxText))
	if len(b) == maxText {
		b = trimPartialRune(b)
	}
	return b, err
}

// trimPartialRune drops an incomplete UTF-8 sequence from the end of b.
func trimPartialRune(b []byte) []byte {
	for i := 1; i <= utf8.UTFMax && i <= len(b); i++ {
		if utf8.RuneStart(b[len(b)-i]) {
			if !utf8.FullRune(b[len(b)-i:]) {
				return b[:len(b)-i]
			}
			break
		}
	}
	return b
}

var (
	bomUTF8    = []byte{0xEF, 0xBB, 0xBF}
	bomUTF16BE = []byte{0xFE, 0xFF}
	bomUTF16LE = []byte{0xFF, 0xFE}
)

// decode converts b to a string: UTF-16 if it has a byte order mark, UTF-8 if valid,
// otherwise Latin-1. A UTF-8 byte order mark is dropped.
func decode(b []byte) string {
	switch {
	case bytes.HasPrefix(b, bomUTF8):
		b = b[3:]
	case bytes.HasPrefix(b, bomUTF16BE):
		return decodeUTF16(b[2:], true)
	case bytes.HasPrefix(b, bomUTF16LE):
		return decodeUTF16(b[2:], false)
	}
	if utf8.Valid(b) {
		return string(b)
	}
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

func decodeUTF16(b []byte, bigEndian bool) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		if bigEndian {
			u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
		} else {
			u[i] = uint16(b[2*i+1])<<8 | uint16(b[2*i])
		}
	}
	return string(utf16.Decode(u))
}

// command returns an extractor that runs an external tool and reads the text from its
// standard output. An argument "{}" is replaced by the path of the document, which for
// a member of an archive is a temporary copy.
func command(name string, args ...string) leaf {
	return func(ctx context.Context, in *input, _ Options) (string, error) {
		path, done, err := in.localPath()
		if err != nil {
			return "", err
		}
		defer done()
		argv := make([]string, len(args))
		for i, a := range args {
			if a == "{}" {
				a = path
			}
			argv[i] = a
		}
		return run(ctx, nil, name, argv...)
	}
}

// run runs an external tool, with env added to its environment, and returns its standard
// output, at most maxText bytes of it. The tool is killed when ctx is cancelled, after
// two minutes, or once it has written maxText bytes, in which case the text written so
// far is returned.
func run(ctx context.Context, env []string, name string, args ...string) (string, error) {
	if _, err := exec.LookPath(name); err != nil {
		return "", fmt.Errorf("%s is not installed", name)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	detach(cmd)
	cmd.WaitDelay = time.Second // don't wait on output pipes held open by stray children
	var out, stderr bytes.Buffer
	stdout := &capWriter{w: &out, n: maxText, full: cancel}
	cmd.Stdout = stdout
	cmd.Stderr = &capWriter{w: &stderr, n: 4096}
	err := cmd.Run()
	switch {
	case stdout.n == 0:
		return decode(trimPartialRune(out.Bytes())), nil
	case (err != nil || out.Len() == 0) && stderr.Len() > 0:
		// Some tools (catppt, xls2csv) report unreadable files only on stderr and exit 0.
		return "", fmt.Errorf("%s: %s", name, strings.TrimSpace(stderr.String()))
	case err != nil:
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return decode(out.Bytes()), nil
}

// capWriter keeps the first n bytes written to it and discards the rest, calling full
// (if set) once the limit is reached.
type capWriter struct {
	w    io.Writer
	n    int
	full func()
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.n > 0 {
		k := min(len(p), c.n)
		c.n -= k
		c.w.Write(p[:k])
		if c.n == 0 && c.full != nil {
			c.full()
		}
	}
	return len(p), nil
}

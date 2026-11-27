// Command concord is a minimal full-text search tool for local files.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/dsaxton/concord/internal/index"
)

const usage = `usage: concord [-db path] <command> [flags] [args]

commands:
  index [-hidden] [-max-size MB] [-retry] [-j N] [-v] path...
        index new and changed files under each path and drop deleted ones
  search [-n N] [-raw] query...
        list files matching every word of query (-raw: FTS5 query syntax)
  stats [-failed]
        count indexed files (-failed: list files whose text could not be extracted)

The index lives at $CONCORD_DB, or $XDG_DATA_HOME/concord/index.db.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "concord:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	global := flag.NewFlagSet("concord", flag.ExitOnError)
	global.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	dbPath := global.String("db", defaultDB(), "index database")
	global.Parse(args)
	if global.NArg() == 0 {
		global.Usage()
		os.Exit(2)
	}
	cmd, args := global.Arg(0), global.Args()[1:]
	fs := flag.NewFlagSet("concord "+cmd, flag.ExitOnError)
	fs.Usage = global.Usage

	switch cmd {
	case "index":
		hidden := fs.Bool("hidden", false, "index hidden files and directories")
		maxMB := fs.Int64("max-size", 100, "skip files larger than this many MB (0: no limit)")
		retry := fs.Bool("retry", false, "retry files whose extraction failed")
		workers := fs.Int("j", 0, "concurrent extractions (default: one per CPU)")
		verbose := fs.Bool("v", false, "print each file as it is indexed")
		fs.Parse(args)
		if fs.NArg() == 0 {
			return errors.New("index: no paths given")
		}
		ix, err := index.Open(*dbPath)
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
			Workers: *workers,
			Log:     os.Stderr,
			Verbose: *verbose,
		})
		fmt.Printf("%d indexed, %d unchanged, %d removed, %d failed\n",
			res.Indexed, res.Unchanged, res.Removed, res.Failed)
		return err

	case "search":
		limit := fs.Int("n", 20, "maximum number of results")
		raw := fs.Bool("raw", false, "treat the query as FTS5 query syntax")
		fs.Parse(args)
		q := strings.Join(fs.Args(), " ")
		if !*raw {
			q = index.Query(q)
		}
		if q == "" {
			return errors.New("search: empty query")
		}
		ix, err := index.Open(*dbPath)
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
			return err
		}
		for _, h := range hits {
			fmt.Println(h.Path)
			if s := strings.Join(strings.Fields(h.Snippet), " "); s != "" {
				fmt.Println("    " + s)
			}
		}
		return nil

	case "stats":
		failed := fs.Bool("failed", false, "list files whose extraction failed")
		fs.Parse(args)
		ix, err := index.Open(*dbPath)
		if err != nil {
			return err
		}
		defer ix.Close()
		docs, failures, err := ix.Stats()
		if err != nil {
			return err
		}
		fmt.Printf("%s\n%d files indexed, %d failed\n", *dbPath, docs, len(failures))
		if *failed {
			for _, f := range failures {
				fmt.Printf("%s: %s\n", f.Path, f.Error)
			}
		}
		return nil
	}
	global.Usage()
	os.Exit(2)
	return nil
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

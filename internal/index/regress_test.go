package index

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mk(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func open(t *testing.T) *Index {
	t.Helper()
	ix, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	return ix
}

func TestUnreadableDirKeepsEntries(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	dir := t.TempDir()
	mk(t, dir, "sub/a.txt", "alpha zebra")
	mk(t, dir, "sub/b.txt", "beta zebra")
	ix := open(t)
	ctx := context.Background()
	if _, err := ix.Update(ctx, []string{dir}, Options{}); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	os.Chmod(sub, 0)
	defer os.Chmod(sub, 0o755)
	if res, err := ix.Update(ctx, []string{dir}, Options{}); err != nil || res.Removed != 0 {
		t.Errorf("update with unreadable dir: %+v %v", res, err)
	}
	if got := paths(t, ix, "zebra"); len(got) != 2 {
		t.Errorf("entries under unreadable dir lost: %v", got)
	}
}

func TestSkippedFilesKept(t *testing.T) {
	dir := t.TempDir()
	mk(t, dir, ".notes/x.txt", "hidden zebra")
	mk(t, dir, "big.txt", "big zebra")
	ix := open(t)
	ctx := context.Background()
	if _, err := ix.Update(ctx, []string{dir}, Options{Hidden: true}); err != nil {
		t.Fatal(err)
	}
	if res, err := ix.Update(ctx, []string{dir}, Options{MaxSize: 4}); err != nil || res.Removed != 0 {
		t.Errorf("update skipping hidden and large files: %+v %v", res, err)
	}
	if got := paths(t, ix, "zebra"); len(got) != 2 {
		t.Errorf("skipped files lost: %v", got)
	}
	os.Remove(filepath.Join(dir, "big.txt"))
	if res, _ := ix.Update(ctx, []string{dir}, Options{}); res.Removed != 1 {
		t.Errorf("deleted file not removed: %+v", res)
	}
}

func TestFailedWriteRolledBack(t *testing.T) {
	dir := t.TempDir()
	mk(t, dir, "bad.txt", "boom zebra")
	ix := open(t)
	// Make the fts insert fail after the docs upsert has run.
	ix.db.Exec(`DROP TABLE fts`)
	if _, err := ix.db.Exec(`CREATE TABLE fts (name, body CHECK (body NOT LIKE '%boom%'))`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := ix.Update(ctx, []string{dir}, Options{}); err == nil {
		t.Fatal("expected the injected write error")
	}
	var docs int
	ix.db.QueryRow(`SELECT count(*) FROM docs`).Scan(&docs)
	if docs != 0 {
		t.Errorf("%d docs rows committed without text", docs)
	}
	ix.db.Exec(`DROP TABLE fts`)
	ix.db.Exec(`CREATE VIRTUAL TABLE fts USING fts5(name, body, tokenize = 'porter unicode61 remove_diacritics 2')`)
	if res, err := ix.Update(ctx, []string{dir}, Options{}); err != nil || res.Indexed != 1 {
		t.Errorf("retry after fault: %+v %v", res, err)
	}
	if got := paths(t, ix, "zebra"); len(got) != 1 {
		t.Errorf("file not searchable after retry: %v", got)
	}
}

func TestCancelDoesNotRecordFailures(t *testing.T) {
	tools := t.TempDir()
	os.WriteFile(filepath.Join(tools, "pdftotext"), []byte("#!/bin/sh\nsleep 30\n"), 0o755)
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	mk(t, dir, "a.pdf", "%PDF-1.4\n")
	ix := open(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ix.Update(ctx, []string{dir}, Options{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("cancel waited %v for the tool", d)
	}
	if st, _ := ix.Stats(); st.Docs != 0 || len(st.Failures) != 0 {
		t.Errorf("interrupted file recorded: %+v", st)
	}
}

func TestOpenPathWithURISyntax(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a?b#c%d.db")
	ix, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	if _, err := os.Stat(p); err != nil {
		t.Errorf("database not at %s: %v", p, err)
	}
	var mode string
	if err := ix.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}
}

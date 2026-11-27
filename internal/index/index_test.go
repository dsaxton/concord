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

func paths(t *testing.T, ix *Index, q string) []string {
	t.Helper()
	hits, err := ix.Search(Query(q), 10, "[", "]")
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	var out []string
	for _, h := range hits {
		out = append(out, filepath.Base(h.Path))
	}
	return out
}

func TestUpdateAndSearch(t *testing.T) {
	dir := t.TempDir()
	mk(t, dir, "a.txt", "the quick brown fox jumps")
	mk(t, dir, "sub/b.md", "a lazy dog sleeps")
	mk(t, dir, ".hidden/c.txt", "fox in hiding")
	mk(t, dir, "broken.docx", "not a zip file")
	mk(t, dir, "image.bin", "\x00\x01\x02")

	ix := open(t)
	update := func() Result {
		t.Helper()
		res, err := ix.Update(context.Background(), []string{dir}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if res := update(); res != (Result{Indexed: 2, Failed: 1}) {
		t.Errorf("first update: %+v", res)
	}
	if got := paths(t, ix, "fox"); len(got) != 1 || got[0] != "a.txt" {
		t.Errorf("fox: %v", got)
	}
	if got := paths(t, ix, "jumping"); len(got) != 1 {
		t.Errorf("stemmed search for jumping: %v", got)
	}
	if got := paths(t, ix, "slee*"); len(got) != 1 || got[0] != "b.md" {
		t.Errorf("prefix search: %v", got)
	}
	if got := paths(t, ix, "broken"); len(got) != 1 {
		t.Errorf("failed file should be findable by name: %v", got)
	}
	if got := paths(t, ix, "fox dog"); len(got) != 0 {
		t.Errorf("all words must match: %v", got)
	}
	hits, _ := ix.Search(Query("brown"), 1, "[", "]")
	if len(hits) != 1 || hits[0].Snippet != "the quick [brown] fox jumps" {
		t.Errorf("snippet: %+v", hits)
	}

	if res := update(); res != (Result{Unchanged: 3}) {
		t.Errorf("second update: %+v", res)
	}

	mk(t, dir, "a.txt", "now about cats")
	future := time.Now().Add(time.Hour)
	os.Chtimes(filepath.Join(dir, "a.txt"), future, future)
	os.Remove(filepath.Join(dir, "sub", "b.md"))
	if res := update(); res != (Result{Indexed: 1, Unchanged: 1, Removed: 1}) {
		t.Errorf("third update: %+v", res)
	}
	if got := paths(t, ix, "fox"); len(got) != 0 {
		t.Errorf("stale text still indexed: %v", got)
	}
	if got := paths(t, ix, "dog"); len(got) != 0 {
		t.Errorf("deleted file still indexed: %v", got)
	}
	if got := paths(t, ix, "cats"); len(got) != 1 {
		t.Errorf("updated text not indexed: %v", got)
	}

	res, err := ix.Update(context.Background(), []string{dir}, Options{Retry: true, Hidden: true})
	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{Indexed: 1, Unchanged: 1, Failed: 1}) {
		t.Errorf("retry with hidden: %+v", res)
	}
	st, err := ix.Stats()
	if err != nil || st.Files != 3 || st.Docs != 3 || len(st.Failures) != 1 {
		t.Errorf("stats: %+v, %v", st, err)
	}
}

func TestUpdateScopedToRoot(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	mk(t, a, "one.txt", "alpha")
	mk(t, b, "two.txt", "beta")
	ix := open(t)
	ctx := context.Background()
	if _, err := ix.Update(ctx, []string{a, b}, Options{}); err != nil {
		t.Fatal(err)
	}
	// Updating only a must leave b's files alone.
	if res, err := ix.Update(ctx, []string{a}, Options{}); err != nil || res.Removed != 0 {
		t.Fatalf("update a: %+v %v", res, err)
	}
	if got := paths(t, ix, "beta"); len(got) != 1 {
		t.Errorf("file outside root was removed: %v", got)
	}
}

func TestQuery(t *testing.T) {
	for in, want := range map[string]string{
		"foo bar":     `"foo" "bar"`,
		`say "hi"`:    `"say" """hi"""`,
		"pre* x-y":    `"pre"* "x-y"`,
		"  * ":        "",
		"AND OR NEAR": `"AND" "OR" "NEAR"`,
	} {
		if got := Query(in); got != want {
			t.Errorf("Query(%q) = %q, want %q", in, got, want)
		}
	}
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

// fakePdftotext puts a pdftotext first on PATH that prints text for any PDF, so a test can
// tell text that was extracted again from text that was kept.
func fakePdftotext(t *testing.T, text string) {
	t.Helper()
	tools := t.TempDir()
	os.WriteFile(filepath.Join(tools, "pdftotext"), []byte("#!/bin/sh\necho '"+text+"'\n"), 0o755)
	t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func update(t *testing.T, ix *Index, opt Options, roots ...string) Result {
	t.Helper()
	res, err := ix.Update(context.Background(), roots, opt)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// hitPaths returns the full paths of the documents matching q.
func hitPaths(t *testing.T, ix *Index, q string) []string {
	t.Helper()
	hits, err := ix.Search(Query(q), 10, "", "")
	if err != nil {
		t.Fatalf("search %q: %v", q, err)
	}
	var out []string
	for _, h := range hits {
		out = append(out, h.Location())
	}
	return out
}

func TestRenamedFolderKeepsText(t *testing.T) {
	home := t.TempDir()
	old, renamed := filepath.Join(home, "drive"), filepath.Join(home, "drive-2")
	mk(t, old, "scans/a.pdf", "%PDF-1.4\n")
	mk(t, old, "b.txt", "plain words")
	ix := open(t)
	fakePdftotext(t, "first extraction")
	update(t, ix, Options{}, old)

	if err := os.Rename(old, renamed); err != nil {
		t.Fatal(err)
	}
	fakePdftotext(t, "second extraction")
	if res := update(t, ix, Options{}, renamed); res != (Result{Moved: 2}) {
		t.Errorf("update after rename: %+v, want both files moved", res)
	}
	if got := hitPaths(t, ix, "first"); len(got) != 1 || got[0] != filepath.Join(renamed, "scans/a.pdf") {
		t.Errorf("kept text found at %v", got)
	}
	if got := hitPaths(t, ix, "second"); len(got) != 0 {
		t.Errorf("moved file extracted again: %v", got)
	}
	if got := hitPaths(t, ix, "plain"); len(got) != 1 || got[0] != filepath.Join(renamed, "b.txt") {
		t.Errorf("old path still indexed: %v", got)
	}
}

func TestMoveWithinRoot(t *testing.T) {
	dir := t.TempDir()
	mk(t, dir, "a/x.txt", "kept words")
	mk(t, dir, "y.txt", "other")
	ix := open(t)
	update(t, ix, Options{}, dir)
	os.Rename(filepath.Join(dir, "a"), filepath.Join(dir, "b"))
	if res := update(t, ix, Options{}, dir); res != (Result{Moved: 1, Unchanged: 1}) {
		t.Errorf("update: %+v", res)
	}
	if got := hitPaths(t, ix, "kept"); len(got) != 1 || got[0] != filepath.Join(dir, "b/x.txt") {
		t.Errorf("kept: %v", got)
	}
}

func TestCopyIsExtracted(t *testing.T) {
	dir := t.TempDir()
	mk(t, dir, "a/x.txt", "copied words")
	ix := open(t)
	update(t, ix, Options{}, dir)
	src := filepath.Join(dir, "a/x.txt")
	info, _ := os.Stat(src)
	mk(t, dir, "b/x.txt", "copied words")
	os.Chtimes(filepath.Join(dir, "b/x.txt"), info.ModTime(), info.ModTime()) // as cp -p
	if res := update(t, ix, Options{}, dir); res != (Result{Indexed: 1, Unchanged: 1}) {
		t.Errorf("update: %+v, want the copy extracted", res)
	}
	if got := hitPaths(t, ix, "copied"); len(got) != 2 {
		t.Errorf("copied: %v, want original and copy", got)
	}
}

func TestMovedFailedFileRetried(t *testing.T) {
	dir := t.TempDir()
	mk(t, dir, "a/broken.docx", "not a zip file")
	ix := open(t)
	update(t, ix, Options{}, dir)
	os.Rename(filepath.Join(dir, "a"), filepath.Join(dir, "b"))
	if res := update(t, ix, Options{Retry: true}, dir); res != (Result{Failed: 1}) {
		t.Errorf("update: %+v, want the failed file extracted again", res)
	}
	st, err := ix.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Failures) != 1 || st.Failures[0].Path != filepath.Join(dir, "b/broken.docx") {
		t.Errorf("failures: %+v", st.Failures)
	}
}

func TestForget(t *testing.T) {
	dir := t.TempDir()
	mk(t, dir, "a/x.txt", "alpha")
	mk(t, dir, "ab/y.txt", "alpha")
	mk(t, dir, "z.txt", "alpha")
	ix := open(t)
	update(t, ix, Options{}, dir)

	if n, err := ix.Forget([]string{filepath.Join(dir, "a")}); err != nil || n != 1 {
		t.Errorf("forget a: %d, %v; want 1 file", n, err)
	}
	if got := paths(t, ix, "alpha"); len(got) != 2 {
		t.Errorf("after forget a: %v, want y.txt and z.txt", got)
	}
	os.RemoveAll(dir)
	if n, err := ix.Forget([]string{dir + string(filepath.Separator)}); err != nil || n != 2 {
		t.Errorf("forget deleted dir: %d, %v; want 2 files", n, err)
	}
	if n, err := ix.Forget([]string{dir}); err != nil || n != 0 {
		t.Errorf("forget again: %d, %v", n, err)
	}
}

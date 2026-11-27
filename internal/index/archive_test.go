package index

import (
	"archive/zip"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	future := time.Now().Add(time.Duration(len(files)) * time.Hour) // a new mtime per rewrite
	os.Chtimes(path, future, future)
}

func locations(t *testing.T, ix *Index, q string) []string {
	t.Helper()
	hits, err := ix.Search(Query(q), 20, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, h := range hits {
		out = append(out, filepath.Base(h.Path)+h.Location()[len(h.Path):])
	}
	sort.Strings(out)
	return out
}

func equal(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestArchiveMembers(t *testing.T) {
	dir := t.TempDir()
	zp := filepath.Join(dir, "bundle.zip")
	writeZip(t, zp, map[string]string{"a.txt": "zebra one", "sub/b.txt": "zebra two", "bad.docx": "not a zip"})
	ix := open(t)
	ctx := context.Background()
	res, err := ix.Update(ctx, []string{dir}, Options{})
	if err != nil || res != (Result{Indexed: 1, Failed: 1}) {
		t.Fatalf("first update: %+v %v", res, err)
	}
	if got := locations(t, ix, "zebra"); !equal(got, "bundle.zip!/a.txt", "bundle.zip!/sub/b.txt") {
		t.Errorf("zebra: %v", got)
	}
	if got := locations(t, ix, "bad"); !equal(got, "bundle.zip", "bundle.zip!/bad.docx") {
		t.Errorf("member names should be searchable: %v", got)
	}
	st, _ := ix.Stats()
	if st.Files != 1 || st.Docs != 4 || len(st.Failures) != 1 || st.Failures[0].Location() != zp+"!/bad.docx" {
		t.Errorf("stats: %+v", st)
	}

	// A failed member makes -retry extract the archive again.
	if res, _ := ix.Update(ctx, []string{dir}, Options{Retry: true}); res.Indexed != 1 {
		t.Errorf("retry: %+v", res)
	}

	// Rewriting the archive replaces its members.
	writeZip(t, zp, map[string]string{"a.txt": "zebra one", "c.txt": "yak"})
	if _, err := ix.Update(ctx, []string{dir}, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := locations(t, ix, "zebra"); !equal(got, "bundle.zip!/a.txt") {
		t.Errorf("removed member still indexed: %v", got)
	}
	if got := locations(t, ix, "yak"); !equal(got, "bundle.zip!/c.txt") {
		t.Errorf("new member not indexed: %v", got)
	}

	// Deleting the archive removes everything inside it.
	os.Remove(zp)
	if res, _ := ix.Update(ctx, []string{dir}, Options{}); res.Removed != 1 {
		t.Errorf("delete: %+v", res)
	}
	if st, _ := ix.Stats(); st.Docs != 0 {
		t.Errorf("documents left after deleting the archive: %+v", st)
	}
}

func TestOldSchemaRebuilt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE docs (id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE, mtime INTEGER NOT NULL, size INTEGER NOT NULL, error TEXT);
		CREATE VIRTUAL TABLE fts USING fts5(name, body);
		INSERT INTO docs (path, mtime, size) VALUES ('/old/file.txt', 1, 1);`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	ix, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	if st, _ := ix.Stats(); st.Docs != 0 {
		t.Errorf("old index not rebuilt: %+v", st)
	}
	dir := t.TempDir()
	writeZip(t, filepath.Join(dir, "a.zip"), map[string]string{"x.txt": "works"})
	if _, err := ix.Update(context.Background(), []string{dir}, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := locations(t, ix, "works"); !equal(got, "a.zip!/x.txt") {
		t.Errorf("rebuilt index: %v", got)
	}
}

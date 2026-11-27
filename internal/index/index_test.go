package index

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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
	put := func(name, content string) {
		t.Helper()
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("a.txt", "the quick brown fox jumps")
	put("sub/b.md", "a lazy dog sleeps")
	put(".hidden/c.txt", "fox in hiding")
	put("broken.docx", "not a zip file")
	put("image.bin", "\x00\x01\x02")

	ix, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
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

	put("a.txt", "now about cats")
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
	docs, failures, err := ix.Stats()
	if err != nil || docs != 3 || len(failures) != 1 {
		t.Errorf("stats: %d docs, %v, %v", docs, failures, err)
	}
}

func TestUpdateScopedToRoot(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(a, "one.txt"), []byte("alpha"), 0o644)
	os.WriteFile(filepath.Join(b, "two.txt"), []byte("beta"), 0o644)
	ix, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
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

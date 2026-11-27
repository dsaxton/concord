// Package index stores extracted document text in a SQLite FTS5 full-text index.
package index

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/dsaxton/concord/internal/extract"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS docs (
	id    INTEGER PRIMARY KEY,
	path  TEXT NOT NULL UNIQUE,
	mtime INTEGER NOT NULL,
	size  INTEGER NOT NULL,
	error TEXT
);
CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(
	name, body,
	tokenize = 'porter unicode61 remove_diacritics 2'
);
`

// Index is a full-text index of files backed by a SQLite database.
type Index struct {
	db *sql.DB
}

// Open opens the index at path, creating it if needed.
func Open(path string) (*Index, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init %s: %w", path, err)
	}
	return &Index{db: db}, nil
}

// Close closes the database.
func (ix *Index) Close() error { return ix.db.Close() }

// Options controls an index update.
type Options struct {
	Hidden  bool      // index hidden files and directories
	MaxSize int64     // skip files larger than this many bytes; 0 means no limit
	Retry   bool      // re-extract unchanged files whose extraction failed before
	Workers int       // concurrent extractions; 0 means one per CPU
	Log     io.Writer // receives one line per failed file; nil discards
	Verbose bool      // also log each file as it is indexed
}

// Result counts what an update did.
type Result struct {
	Indexed, Unchanged, Removed, Failed int
}

type known struct {
	mtime, size int64
	failed      bool
}

type job struct {
	path        string
	mtime, size int64
	fn          extract.Func
}

type extracted struct {
	job
	text string
	err  error
}

// Update brings the index in line with the files under roots: new and modified files are
// extracted and indexed, and indexed files under roots that no longer exist are removed.
// Files that exist but are skipped (hidden, too large, or in a directory that cannot be
// read) keep whatever was indexed for them before.
// If ctx is cancelled, work done so far is kept and nothing is removed.
func (ix *Index) Update(ctx context.Context, roots []string, opt Options) (Result, error) {
	var res Result
	if opt.Workers <= 0 {
		opt.Workers = runtime.NumCPU()
	}
	if opt.Log == nil {
		opt.Log = io.Discard
	}
	for i, r := range roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			return res, err
		}
		if _, err := os.Stat(abs); err != nil {
			return res, err
		}
		roots[i] = abs
	}
	prev, err := ix.under(roots)
	if err != nil {
		return res, err
	}

	jobs := make(chan job)
	out := make(chan extracted)
	var wg sync.WaitGroup
	for range opt.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				text, err := j.fn(ctx, j.path)
				out <- extracted{j, text, err}
			}
		}()
	}

	seen := map[string]bool{} // files found on disk
	var keep []string         // paths whose indexed files are kept without being walked
	var unchanged int
	var walkErr error
	go func() {
		defer func() { wg.Wait(); close(out) }()
		defer close(jobs)
		for _, root := range roots {
			walkErr = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil {
					fmt.Fprintf(opt.Log, "%s: %v\n", path, err)
					keep = append(keep, path)
					return nil
				}
				if path != root && !opt.Hidden && strings.HasPrefix(d.Name(), ".") {
					keep = append(keep, path)
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if !d.Type().IsRegular() || seen[path] {
					return nil
				}
				seen[path] = true
				info, err := d.Info()
				if err != nil || opt.MaxSize > 0 && info.Size() > opt.MaxSize {
					return nil
				}
				j := job{path: path, mtime: info.ModTime().UnixNano(), size: info.Size()}
				if p, ok := prev[path]; ok && p.mtime == j.mtime && p.size == j.size && !(p.failed && opt.Retry) {
					unchanged++
					return nil
				}
				if j.fn = extract.For(path); j.fn == nil {
					seen[path] = false // no longer indexable
					return nil
				}
				select {
				case jobs <- j:
				case <-ctx.Done():
					return ctx.Err()
				}
				return nil
			})
			if walkErr != nil {
				return
			}
		}
	}()

	w := &writer{db: ix.db}
	var dbErr error
	for e := range out {
		if ctx.Err() != nil {
			continue // an interrupted extraction is not a failure of the file
		}
		if e.err != nil {
			res.Failed++
			fmt.Fprintf(opt.Log, "%s: %v\n", e.path, e.err)
		} else {
			res.Indexed++
			if opt.Verbose {
				fmt.Fprintln(opt.Log, e.path)
			}
		}
		if dbErr == nil {
			dbErr = w.put(e)
		}
	}
	res.Unchanged = unchanged
	if walkErr == nil {
		walkErr = ctx.Err() // cancelled after the walk finished: still remove nothing
	}
	if walkErr == nil && dbErr == nil {
		for path := range prev {
			if seen[path] || within(path, keep) {
				continue
			}
			if dbErr = w.remove(path); dbErr != nil {
				break
			}
			res.Removed++
		}
	}
	if dbErr != nil {
		w.rollback()
		return res, dbErr
	}
	if err := w.commit(); err != nil {
		return res, err
	}
	return res, walkErr
}

// within reports whether path is one of dirs or below one of them.
func within(path string, dirs []string) bool {
	for _, d := range dirs {
		if path == d || strings.HasPrefix(path, d+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// under returns the indexed files at or below any of roots.
func (ix *Index) under(roots []string) (map[string]known, error) {
	out := map[string]known{}
	for _, root := range roots {
		lo := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)
		hi := lo[:len(lo)-1] + string(rune(filepath.Separator+1))
		rows, err := ix.db.Query(
			`SELECT path, mtime, size, error IS NOT NULL FROM docs WHERE path = ? OR (path >= ? AND path < ?)`,
			root, lo, hi)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var path string
			var k known
			if err := rows.Scan(&path, &k.mtime, &k.size, &k.failed); err != nil {
				rows.Close()
				return nil, err
			}
			out[path] = k
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// writer applies changes in batched transactions.
type writer struct {
	db *sql.DB
	tx *sql.Tx
	n  int
}

const batchSize = 200

func (w *writer) begin() error {
	if w.tx != nil {
		return nil
	}
	tx, err := w.db.Begin()
	w.tx = tx
	return err
}

func (w *writer) step() error {
	if w.n++; w.n >= batchSize {
		return w.commit()
	}
	return nil
}

// rollback discards the changes since the last commit.
func (w *writer) rollback() {
	if w.tx != nil {
		w.tx.Rollback()
		w.tx, w.n = nil, 0
	}
}

func (w *writer) commit() error {
	if w.tx == nil {
		return nil
	}
	err := w.tx.Commit()
	w.tx, w.n = nil, 0
	return err
}

// put records a file and replaces its indexed text. A failed extraction is recorded with
// its error and only the file name indexed, so it is not retried until the file changes.
func (w *writer) put(e extracted) error {
	if err := w.begin(); err != nil {
		return err
	}
	var errText sql.NullString
	if e.err != nil {
		errText = sql.NullString{String: e.err.Error(), Valid: true}
	}
	var id int64
	err := w.tx.QueryRow(`
		INSERT INTO docs (path, mtime, size, error) VALUES (?, ?, ?, ?)
		ON CONFLICT (path) DO UPDATE SET mtime = excluded.mtime, size = excluded.size, error = excluded.error
		RETURNING id`, e.path, e.mtime, e.size, errText).Scan(&id)
	if err != nil {
		return err
	}
	if _, err := w.tx.Exec(`DELETE FROM fts WHERE rowid = ?`, id); err != nil {
		return err
	}
	if _, err := w.tx.Exec(`INSERT INTO fts (rowid, name, body) VALUES (?, ?, ?)`,
		id, filepath.Base(e.path), e.text); err != nil {
		return err
	}
	return w.step()
}

func (w *writer) remove(path string) error {
	if err := w.begin(); err != nil {
		return err
	}
	var id int64
	if err := w.tx.QueryRow(`DELETE FROM docs WHERE path = ? RETURNING id`, path).Scan(&id); err != nil {
		return err
	}
	if _, err := w.tx.Exec(`DELETE FROM fts WHERE rowid = ?`, id); err != nil {
		return err
	}
	return w.step()
}

// Hit is one search result.
type Hit struct {
	Path    string
	Snippet string
}

// Search returns up to limit files matching the FTS5 query q, best first. Matched terms in
// snippets are wrapped in open and close.
func (ix *Index) Search(q string, limit int, open, close string) ([]Hit, error) {
	rows, err := ix.db.Query(`
		SELECT d.path, snippet(fts, 1, ?, ?, '…', 24)
		FROM fts JOIN docs d ON d.id = fts.rowid
		WHERE fts MATCH ?
		ORDER BY bm25(fts, 5.0, 1.0)
		LIMIT ?`, open, close, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.Path, &h.Snippet); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// Query turns free text into an FTS5 query matching files that contain every word.
// A word ending in * matches as a prefix.
func Query(text string) string {
	var terms []string
	for _, w := range strings.Fields(text) {
		prefix := strings.HasSuffix(w, "*")
		if w = strings.TrimRight(w, "*"); w == "" {
			continue
		}
		t := `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
		if prefix {
			t += "*"
		}
		terms = append(terms, t)
	}
	return strings.Join(terms, " ")
}

// Failure is a file whose text could not be extracted.
type Failure struct {
	Path, Error string
}

// Stats reports the number of indexed files and the files that failed extraction.
func (ix *Index) Stats() (docs int, failures []Failure, err error) {
	if err := ix.db.QueryRow(`SELECT count(*) FROM docs`).Scan(&docs); err != nil {
		return 0, nil, err
	}
	rows, err := ix.db.Query(`SELECT path, error FROM docs WHERE error IS NOT NULL ORDER BY path`)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f Failure
		if err := rows.Scan(&f.Path, &f.Error); err != nil {
			return 0, nil, err
		}
		failures = append(failures, f)
	}
	return docs, failures, rows.Err()
}

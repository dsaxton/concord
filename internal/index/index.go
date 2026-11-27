// Package index stores extracted document text in a SQLite FTS5 full-text index.
package index

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/dsaxton/concord/internal/extract"

	_ "modernc.org/sqlite"
)

// schemaVersion is kept in PRAGMA user_version, and changes with the tables or with what
// extraction records in them. An index from an older version is rebuilt empty: it only
// caches extracted text, so the next update fills it again.
const schemaVersion = 3

// Each file has a row with member "" and, if it is an archive or email, one row per
// document inside it. mtime and size are those of the file itself.
const schema = `
CREATE TABLE IF NOT EXISTS docs (
	id     INTEGER PRIMARY KEY,
	path   TEXT NOT NULL,
	member TEXT NOT NULL DEFAULT '',
	mtime  INTEGER NOT NULL,
	size   INTEGER NOT NULL,
	error  TEXT,
	UNIQUE (path, member)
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
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := initSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("init %s: %w", path, err)
	}
	return &Index{db: db}, nil
}

// dsn is the driver data source name for the database at path: a file: URI, so that
// a '?', '#' or '%' in the path is escaped rather than read as URI syntax.
func dsn(path string) string {
	p := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" {
		p = "/" + p // C:/x -> file:///C:/x
	}
	u := url.URL{Scheme: "file", Path: p}
	return u.String() + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
}

func initSchema(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	switch {
	case v > schemaVersion:
		return fmt.Errorf("index was created by a newer version of concord")
	case v < schemaVersion:
		if _, err := db.Exec(`DROP TABLE IF EXISTS docs; DROP TABLE IF EXISTS fts`); err != nil {
			return err
		}
	}
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	_, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion))
	return err
}

// Close closes the database.
func (ix *Index) Close() error { return ix.db.Close() }

// Options controls an index update.
type Options struct {
	Hidden  bool      // index hidden files and directories
	MaxSize int64     // skip files larger than this many bytes; 0 means no limit
	Retry   bool      // re-extract unchanged files whose extraction failed before
	OCR     bool      // read PDF pages that have no text, such as scans, with OCR
	Workers int       // concurrent extractions; 0 means one per CPU
	Log     io.Writer // receives one line per failed document; nil discards
	Verbose bool      // also log each file as it is indexed
}

// Result counts what an update did. Failed counts documents, including members of
// archives and email attachments; the other counts are of files.
type Result struct {
	Indexed, Moved, Unchanged, Removed, Failed int
}

type known struct {
	mtime, size int64
	failed      bool
}

type job struct {
	path        string
	mtime, size int64
	from        string // the indexed file this one was moved from, if any
	reuse       bool   // keep the documents indexed for from instead of extracting
}

// stamp is what a file keeps when it or its folder is moved or renamed: its name, size
// and modification time.
type stamp struct {
	name        string
	size, mtime int64
}

type extracted struct {
	job
	docs []extract.Doc // docs[0] is the file itself
}

// Update brings the index in line with the files under roots: new and modified files are
// extracted and indexed, and indexed files under roots that no longer exist are removed.
// Files that exist but are skipped (hidden, too large, or in a directory that cannot be
// read) keep whatever was indexed for them before. A new file with the name, size and
// modification time of an indexed file that no longer exists, anywhere in the index, is
// taken to have moved: it keeps that file's documents instead of being extracted again.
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
	all := map[string]known{}
	if err := ix.scan(all, ""); err != nil {
		return res, err
	}
	byStamp := map[stamp][]string{}
	for p, k := range all {
		s := stamp{filepath.Base(p), k.size, k.mtime}
		byStamp[s] = append(byStamp[s], p)
	}
	claimed := map[string]bool{} // indexed files found to have moved
	// origin returns the indexed file that the new file j was moved from, if any.
	origin := func(j job) (string, known) {
		for _, p := range byStamp[stamp{filepath.Base(j.path), j.size, j.mtime}] {
			if _, err := os.Lstat(p); !claimed[p] && errors.Is(err, fs.ErrNotExist) {
				claimed[p] = true
				return p, all[p]
			}
		}
		return "", known{}
	}

	jobs := make(chan job)
	out := make(chan extracted)
	var wg sync.WaitGroup
	for range opt.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				out <- extracted{j, extract.Extract(ctx, j.path, extract.Options{OCR: opt.OCR})}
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
				p, ok := prev[path]
				if ok && p.mtime == j.mtime && p.size == j.size && !(p.failed && opt.Retry) {
					unchanged++
					return nil
				}
				if !ok {
					var from known
					if j.from, from = origin(j); j.from != "" && !(from.failed && opt.Retry) {
						j.reuse = true
						select {
						case out <- extracted{job: j}:
						case <-ctx.Done():
							return ctx.Err()
						}
						return nil
					}
				}
				if extract.Detect(path) == "" {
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
	moved := map[string]bool{} // old paths of moved files
	for e := range out {
		if ctx.Err() != nil {
			continue // an interrupted extraction is not a failure of the file
		}
		if e.from != "" {
			moved[e.from] = true
		}
		if e.reuse {
			res.Moved++
			if opt.Verbose {
				fmt.Fprintf(opt.Log, "%s (moved from %s)\n", e.path, e.from)
			}
			if dbErr == nil {
				dbErr = w.move(e.from, e.path)
			}
			continue
		}
		for _, d := range e.docs {
			if d.Err != nil {
				res.Failed++
				fmt.Fprintf(opt.Log, "%s: %v\n", Location(e.path, d.Member), d.Err)
			}
		}
		if e.docs[0].Err == nil {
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
			if seen[path] || moved[path] || within(path, keep) {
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

// Location names a document: the file at path, or a member inside it.
func Location(path, member string) string {
	if member == "" {
		return path
	}
	return path + extract.MemberSep + member
}

// under returns the indexed files at or below any of roots.
func (ix *Index) under(roots []string) (map[string]known, error) {
	out := map[string]known{}
	for _, root := range roots {
		// Paths below root sort in [root+sep, root+(sep+1)), as no byte falls between
		// the two. A range, unlike LIKE, needs no escaping of % and _ and can use the
		// UNIQUE (path, member) index.
		lo := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)
		hi := lo[:len(lo)-1] + string(rune(filepath.Separator+1))
		if err := ix.scan(out, `WHERE path = ? OR (path >= ? AND path < ?)`, root, lo, hi); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// scan adds the indexed files that where selects to out. A file counts as failed if the
// file itself or any document inside it failed.
func (ix *Index) scan(out map[string]known, where string, args ...any) error {
	rows, err := ix.db.Query(`
		SELECT path,
			max(CASE WHEN member = '' THEN mtime END),
			max(CASE WHEN member = '' THEN size END),
			max(error IS NOT NULL)
		FROM docs `+where+` GROUP BY path`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		var mtime, size sql.NullInt64
		var k known
		if err := rows.Scan(&path, &mtime, &size, &k.failed); err != nil {
			return err
		}
		k.mtime, k.size = mtime.Int64, size.Int64
		if !mtime.Valid {
			k.mtime = -1 // no row for the file itself: extract it again
		}
		out[path] = k
	}
	return rows.Err()
}

// Forget removes everything indexed at or below each of paths, whether or not they still
// exist, and returns how many files it removed.
func (ix *Index) Forget(paths []string) (int, error) {
	roots := make([]string, len(paths))
	for i, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return 0, err
		}
		roots[i] = abs
	}
	files, err := ix.under(roots)
	if err != nil {
		return 0, err
	}
	w := &writer{db: ix.db}
	for p := range files {
		if err := w.remove(p); err != nil {
			w.rollback()
			return 0, err
		}
	}
	return len(files), w.commit()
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

// put replaces everything indexed for a file, and for the file it was moved from, with its
// newly extracted documents. A
// failed document is recorded with its error and indexed with its name and whatever
// text was extracted, so it is not retried until the file changes or -retry is given.
func (w *writer) put(e extracted) error {
	if err := w.begin(); err != nil {
		return err
	}
	if err := w.delete(e.path); err != nil {
		return err
	}
	if e.from != "" {
		if err := w.delete(e.from); err != nil {
			return err
		}
	}
	for _, d := range e.docs {
		var errText sql.NullString
		if d.Err != nil {
			errText = sql.NullString{String: d.Err.Error(), Valid: true}
		}
		var id int64
		err := w.tx.QueryRow(`
			INSERT INTO docs (path, member, mtime, size, error) VALUES (?, ?, ?, ?, ?)
			RETURNING id`, e.path, d.Member, e.mtime, e.size, errText).Scan(&id)
		if err != nil {
			return err
		}
		if _, err := w.tx.Exec(`INSERT INTO fts (rowid, name, body) VALUES (?, ?, ?)`,
			id, docName(e.path, d.Member), d.Text); err != nil {
			return err
		}
	}
	return w.step()
}

// docName is the file name of a document: the base name of the file, or of the
// innermost member.
func docName(path, member string) string {
	if member == "" {
		return filepath.Base(path)
	}
	if i := strings.LastIndex(member, extract.MemberSep); i >= 0 {
		member = member[i+len(extract.MemberSep):]
	}
	return member[strings.LastIndex(member, "/")+1:]
}

// move gives the documents indexed for the file at from to the file at to, which has the
// same name, so the indexed names stay right.
func (w *writer) move(from, to string) error {
	if err := w.begin(); err != nil {
		return err
	}
	if _, err := w.tx.Exec(`UPDATE docs SET path = ? WHERE path = ?`, to, from); err != nil {
		return err
	}
	return w.step()
}

func (w *writer) remove(path string) error {
	if err := w.begin(); err != nil {
		return err
	}
	if err := w.delete(path); err != nil {
		return err
	}
	return w.step()
}

// delete removes a file and the documents inside it.
func (w *writer) delete(path string) error {
	if _, err := w.tx.Exec(`DELETE FROM fts WHERE rowid IN (SELECT id FROM docs WHERE path = ?)`, path); err != nil {
		return err
	}
	_, err := w.tx.Exec(`DELETE FROM docs WHERE path = ?`, path)
	return err
}

// Hit is one search result: a file, or a document inside one.
type Hit struct {
	Path    string
	Member  string
	Snippet string
}

// Location names the matching document.
func (h Hit) Location() string { return Location(h.Path, h.Member) }

// Search returns up to limit files matching the FTS5 query q, best first. Matched terms in
// snippets are wrapped in open and close.
func (ix *Index) Search(q string, limit int, open, close string) ([]Hit, error) {
	rows, err := ix.db.Query(`
		SELECT d.path, d.member, snippet(fts, 1, ?, ?, '…', 24)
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
		if err := rows.Scan(&h.Path, &h.Member, &h.Snippet); err != nil {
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

// Failure is a document whose text could not be extracted.
type Failure struct {
	Path, Member, Error string
}

// Location names the failed document.
func (f Failure) Location() string { return Location(f.Path, f.Member) }

// Stats describes the contents of the index.
type Stats struct {
	Files    int // files indexed
	Docs     int // documents indexed: files plus the members of archives and emails
	Failures []Failure
}

// Stats reports what the index holds and which documents failed extraction.
func (ix *Index) Stats() (Stats, error) {
	var st Stats
	if err := ix.db.QueryRow(`SELECT count(DISTINCT path), count(*) FROM docs`).Scan(&st.Files, &st.Docs); err != nil {
		return st, err
	}
	rows, err := ix.db.Query(`SELECT path, member, error FROM docs WHERE error IS NOT NULL ORDER BY path, member`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var f Failure
		if err := rows.Scan(&f.Path, &f.Member, &f.Error); err != nil {
			return st, err
		}
		st.Failures = append(st.Failures, f)
	}
	return st, rows.Err()
}

package extract

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// Limits on what is read from inside one file, against archive bombs.
const (
	maxDepth   = 5       // containers nested inside each other
	maxMembers = 10000   // members read
	maxMember  = maxText // bytes in one member; larger members are listed but not read
	maxTotal   = 1 << 30 // bytes read from all members together
	maxEntries = 100000  // entries listed, including those skipped and not read
	maxInflate = 4 << 30 // bytes decompressed from one stream, including skipped members
)

// maxFileText caps the text of all documents in one file together, which is held in
// memory until the file is indexed. A variable so tests can lower it.
var maxFileText int64 = 1 << 30

var (
	errTooDeep = errors.New("archives nested too deeply; members not read")
	errLimit   = fmt.Errorf("archive exceeds %d members or %d GiB; remaining members not read", maxMembers, maxTotal>>30)
	errSkip    = errors.New("member too large")
	errEntries = fmt.Errorf("archive lists more than %d entries; remaining entries not read", maxEntries)
	errInflate = fmt.Errorf("decompressed content exceeds %d GiB; remaining content not read", maxInflate>>30)
	errText    = errors.New("documents in this file exceed the limit on text in one file; the rest is not indexed")
)

// extraction collects the documents found in one file.
type extraction struct {
	ctx     context.Context
	opt     Options
	docs    []Doc
	used    map[string]bool // member paths assigned so far
	members int
	entries int
	bytes   int64
	text    int64 // bytes of text in docs
}

// add appends a document, cutting its text to what is left of maxFileText.
func (x *extraction) add(d Doc) {
	d.Text = x.fit(d.Text, &d.Err)
	x.docs = append(x.docs, d)
}

// fit returns text cut to what is left of maxFileText and counts it, setting *err to
// errText if text was cut and *err is nil.
func (x *extraction) fit(text string, err *error) string {
	if room := max(maxFileText-x.text, 0); int64(len(text)) > room {
		text = string(trimPartialRune([]byte(text[:room])))
		if *err == nil {
			*err = errText
		}
	}
	x.text += int64(len(text))
	return text
}

// extract adds the documents in in, which is found at member, to x.docs.
func (x *extraction) extract(in *input, member string, depth int) {
	kind := detect(in)
	if formats[kind].container && depth >= maxDepth {
		x.docs = append(x.docs, Doc{Member: member, Err: errTooDeep})
		return
	}
	switch kind {
	case "":
	case ".zip":
		x.zip(in, member, depth)
	case ".tar":
		r, err := in.open()
		if err != nil {
			x.docs = append(x.docs, Doc{Member: member, Err: err})
			return
		}
		defer r.Close()
		x.tar(r, member, depth)
	case ".gz", ".bz2":
		x.decompress(in, kind, member, depth)
	case ".eml":
		x.mail(in, member, depth)
	default:
		text, err := formats[kind].leaf(x.ctx, in, x.opt)
		x.add(Doc{Member: member, Text: text, Err: err})
	}
}

// child returns the member path of name inside parent, made unique within the file.
func (x *extraction) child(parent, name string) string {
	m := name
	if parent != "" {
		m = parent + MemberSep + name
	}
	for i, base := 2, m; x.used[m]; i++ {
		m = fmt.Sprintf("%s (%d)", base, i)
	}
	x.used[m] = true
	return m
}

// take reads one member from r within the limits. It returns errSkip for a member over
// maxMember, and errLimit once the file's member count or total size is exhausted.
func (x *extraction) take(r io.Reader) ([]byte, error) {
	if x.members >= maxMembers {
		return nil, errLimit
	}
	x.members++
	b, err := io.ReadAll(io.LimitReader(r, maxMember+1))
	x.bytes += int64(len(b))
	switch {
	case err != nil:
		return nil, err
	case len(b) > maxMember:
		return nil, errSkip
	case x.bytes > maxTotal:
		return nil, errLimit
	}
	return b, nil
}

// entry is a regular file in an archive.
type entry struct {
	name string
	size int64
	open func() (io.ReadCloser, error)
}

// archive adds a document for the container at member, whose text lists the names of
// its entries (as many as fit in maxText), then the documents in each entry that next
// yields until io.EOF.
func (x *extraction) archive(member string, depth int, next func() (*entry, error)) {
	x.docs = append(x.docs, Doc{Member: member})
	self := len(x.docs) - 1
	var names strings.Builder
	defer func() {
		d := &x.docs[self]
		d.Text = x.fit(names.String(), &d.Err)
	}()
	for {
		if err := x.ctx.Err(); err != nil {
			x.docs[self].Err = err
			return
		}
		e, err := next()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			x.docs[self].Err = err
			return
		}
		if x.entries++; x.entries > maxEntries {
			x.docs[self].Err = errEntries
			return
		}
		e.name = strings.TrimPrefix(path.Clean("/"+e.name), "/") // "./a/../b" -> "b"
		if names.Len()+1+len(e.name) <= maxText {
			if names.Len() > 0 {
				names.WriteByte('\n')
			}
			names.WriteString(e.name)
		}
		if junk(e.name) || e.size > maxMember {
			continue
		}
		r, err := e.open()
		if err != nil {
			x.docs = append(x.docs, Doc{Member: x.child(member, e.name), Err: err})
			continue
		}
		data, err := x.take(r)
		r.Close()
		switch {
		case errors.Is(err, errSkip):
			continue
		case errors.Is(err, errLimit):
			x.docs[self].Err = err
			return
		case err != nil:
			x.docs = append(x.docs, Doc{Member: x.child(member, e.name), Err: err})
			continue
		}
		x.extract(&input{name: e.name, data: data}, x.child(member, e.name), depth+1)
	}
}

// junk reports whether an archive entry is metadata rather than content: hidden files
// and the resource forks macOS adds to zips.
func junk(name string) bool {
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || part == "__MACOSX" {
			return true
		}
	}
	return false
}

func (x *extraction) zip(in *input, member string, depth int) {
	zr, done, err := in.zip()
	if err != nil {
		x.docs = append(x.docs, Doc{Member: member, Err: err})
		return
	}
	defer done()
	i := 0
	x.archive(member, depth, func() (*entry, error) {
		for i < len(zr.File) {
			f := zr.File[i]
			i++
			if f.Mode().IsRegular() {
				return &entry{name: f.Name, size: int64(min(f.UncompressedSize64, 1<<62)), open: f.Open}, nil
			}
		}
		return nil, io.EOF
	})
}

func (x *extraction) tar(r io.Reader, member string, depth int) {
	tr := tar.NewReader(r)
	x.archive(member, depth, func() (*entry, error) {
		for {
			h, err := tr.Next()
			if err != nil {
				return nil, err
			}
			if h.FileInfo().Mode().IsRegular() {
				return &entry{name: h.Name, size: h.Size, open: func() (io.ReadCloser, error) {
					return io.NopCloser(tr), nil
				}}, nil
			}
		}
	})
}

// decompress extracts the content of a gzip or bzip2 file as if it were the file itself.
// A compressed tar archive is read as a stream; anything else is decompressed in memory.
func (x *extraction) decompress(in *input, kind, member string, depth int) {
	fail := func(err error) { x.docs = append(x.docs, Doc{Member: member, Err: err}) }
	f, err := in.open()
	if err != nil {
		fail(err)
		return
	}
	defer f.Close()
	var r io.Reader
	if kind == ".gz" {
		zr, err := gzip.NewReader(f)
		if err != nil {
			fail(err)
			return
		}
		defer zr.Close()
		r = zr
	} else {
		r = bzip2.NewReader(f)
	}
	// A tar stream inflates skipped members too, inside tar.Reader.Next, where neither
	// the member limits nor the context check between entries apply.
	r = &inflation{ctx: x.ctx, r: r}
	br := bufio.NewReaderSize(r, 4096)
	if head, _ := br.Peek(512); isTar(head) {
		x.tar(br, member, depth+1)
		return
	}
	data, err := x.take(br)
	if errors.Is(err, errSkip) {
		err = fmt.Errorf("decompressed content larger than %d MiB", maxMember>>20)
	}
	if err != nil {
		fail(err)
		return
	}
	x.extract(&input{name: uncompressedName(in.name), data: data}, member, depth+1)
}

// inflation reads a decompressed stream, failing once the context is done or more
// than maxInflate bytes have come out of it.
type inflation struct {
	ctx context.Context
	r   io.Reader
	n   int64
}

func (d *inflation) Read(p []byte) (int, error) {
	if err := d.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := d.r.Read(p)
	if d.n += int64(n); d.n > maxInflate {
		return n, errInflate
	}
	return n, err
}

// isTar reports whether head starts with a POSIX or GNU tar header.
func isTar(head []byte) bool {
	return len(head) >= 262 && bytes.Equal(head[257:262], []byte("ustar"))
}

// uncompressedName is the name of a compressed file's content: "a.pdf.gz" holds
// "a.pdf" and "a.tgz" holds "a.tar".
func uncompressedName(name string) string {
	ext := path.Ext(name)
	switch strings.ToLower(ext) {
	case ".gz", ".gzip", ".bz2":
		return strings.TrimSuffix(name, ext)
	case ".tgz", ".tbz", ".tbz2":
		return strings.TrimSuffix(name, ext) + ".tar"
	}
	return name
}

package extract

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
)

// input is a document to extract: a file on disk, or a member of an archive or email
// held in memory.
type input struct {
	name string // file name or member path; its extension is a fallback for detection
	path string // the file on disk, or "" for a member held in data
	data []byte
}

func fileInput(path string) *input { return &input{name: path, path: path} }

func (in *input) open() (io.ReadCloser, error) {
	if in.path == "" {
		return io.NopCloser(bytes.NewReader(in.data)), nil
	}
	return os.Open(in.path)
}

// readAll returns the content, at most maxText bytes of it.
func (in *input) readAll() ([]byte, error) {
	if in.path == "" {
		return in.data, nil // members are already limited to maxMember
	}
	f, err := os.Open(in.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readCapped(f)
}

// head returns up to the first n bytes of the content.
func (in *input) head(n int) []byte {
	if in.path == "" {
		return in.data[:min(n, len(in.data))]
	}
	f, err := os.Open(in.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, n)
	n, _ = io.ReadFull(f, buf)
	return buf[:n]
}

// readerAt gives random access to the content; done releases it.
func (in *input) readerAt() (r io.ReaderAt, size int64, done func(), err error) {
	if in.path == "" {
		return bytes.NewReader(in.data), int64(len(in.data)), func() {}, nil
	}
	f, err := os.Open(in.path)
	if err != nil {
		return nil, 0, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, nil, err
	}
	return f, fi.Size(), func() { f.Close() }, nil
}

// zip opens the content as a zip archive; done releases it.
func (in *input) zip() (zr *zip.Reader, done func(), err error) {
	r, size, done, err := in.readerAt()
	if err != nil {
		return nil, nil, err
	}
	if zr, err = zip.NewReader(r, size); err != nil {
		done()
		return nil, nil, err
	}
	return zr, done, nil
}

// localPath returns a file on disk holding the content, for external tools: the file
// itself, or a temporary copy of a member that done removes.
func (in *input) localPath() (path string, done func(), err error) {
	if in.path != "" {
		return in.path, func() {}, nil
	}
	f, err := os.CreateTemp("", "concord-*")
	if err != nil {
		return "", nil, err
	}
	done = func() { os.Remove(f.Name()) }
	_, err = f.Write(in.data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		done()
		return "", nil, err
	}
	return f.Name(), done, nil
}

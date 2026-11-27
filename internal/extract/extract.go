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

// Func extracts the plain text of the file at path.
type Func func(ctx context.Context, path string) (string, error)

// builtin adapts an extractor that runs in-process and finishes quickly, so it does not
// need to watch for cancellation.
func builtin(f func(path string) (string, error)) Func {
	return func(_ context.Context, path string) (string, error) { return f(path) }
}

// Text reads a plain text file.
func Text(path string) (string, error) {
	b, err := readFile(path)
	if err != nil {
		return "", err
	}
	return decode(b), nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readCapped(f)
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

// PDF extracts text with pdftotext from poppler-utils.
func PDF(ctx context.Context, path string) (string, error) {
	return run(ctx, "pdftotext", "-q", "-enc", "UTF-8", path, "-")
}

// command returns an extractor that runs an external tool with args followed by the
// file path and reads the text from its standard output.
func command(name string, args ...string) Func {
	return func(ctx context.Context, path string) (string, error) {
		return run(ctx, name, append(append([]string(nil), args...), path)...)
	}
}

// run runs an external tool and returns its standard output, at most maxText bytes of it.
// The tool is killed when ctx is cancelled, after two minutes, or once it has written
// maxText bytes, in which case the text written so far is returned.
func run(ctx context.Context, name string, args ...string) (string, error) {
	if _, err := exec.LookPath(name); err != nil {
		return "", fmt.Errorf("%s is not installed", name)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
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

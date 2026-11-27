// Package extract turns documents of various formats into plain text for indexing.
package extract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// maxText caps how many bytes of text are read from a single file or archive entry.
const maxText = 64 << 20

// Func extracts the plain text of the file at path.
type Func func(path string) (string, error)

var byExt = map[string]Func{
	".pdf":   PDF,
	".html":  HTML,
	".htm":   HTML,
	".xhtml": HTML,
	".docx":  DOCX,
	".docm":  DOCX,
	".xlsx":  XLSX,
	".xlsm":  XLSX,
	".pptx":  PPTX,
	".pptm":  PPTX,
	".odt":   ODF,
	".ods":   ODF,
	".odp":   ODF,
	".epub":  EPUB,
	".rtf":   RTF,
	".eml":   EML,
	".doc":   command("antiword", "-w", "0"),
	".xls":   command("xls2csv", "-q", "0"),
	".ppt":   command("catppt"),
}

// For returns the extractor for path, or nil if the file is not a supported type.
// Files with an unknown extension are sniffed and treated as text if they look like text.
func For(path string) Func {
	if f, ok := byExt[strings.ToLower(filepath.Ext(path))]; ok {
		return f
	}
	switch ct := sniff(path); {
	case strings.HasPrefix(ct, "text/html"):
		return HTML
	case strings.HasPrefix(ct, "text/"):
		return Text
	}
	return nil
}

func sniff(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, _ := io.ReadFull(f, buf)
	if n == 0 {
		return ""
	}
	return http.DetectContentType(buf[:n])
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
	return io.ReadAll(io.LimitReader(f, maxText))
}

// decode converts b to a string: UTF-16 if it has a byte order mark, UTF-8 if valid,
// otherwise Latin-1.
func decode(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}):
		b = b[3:]
	case bytes.HasPrefix(b, []byte{0xFE, 0xFF}):
		return decodeUTF16(b[2:], true)
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE}):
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
func PDF(path string) (string, error) {
	return run(path, "pdftotext", "-q", "-enc", "UTF-8", path, "-")
}

// command returns an extractor that runs an external tool with args followed by the
// file path and reads the text from its standard output.
func command(name string, args ...string) Func {
	return func(path string) (string, error) {
		return run(path, name, append(args, path)...)
	}
}

func run(path, name string, args ...string) (string, error) {
	if _, err := exec.LookPath(name); err != nil {
		return "", fmt.Errorf("%s is not installed", name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%s: %s", name, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return decode(out), nil
}

package extract

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// For returns the extractor for path, or nil if the file is not a supported type.
func For(path string) Func {
	return byExt[Detect(path)]
}

// Detect returns the format of the file at path as the extension conventionally used for
// it (".pdf", ".docx", ".txt", ...), or "" if the file is not a supported type.
//
// The file's content decides first: signatures identify PDF and RTF, zip containers are
// told apart by their manifest entries (Office Open XML, OpenDocument, EPUB), and OLE2
// compound files by their stream names (legacy Word, Excel, PowerPoint). Email is
// recognized by its header block and HTML by its markup. When the content is not
// conclusive, a supported extension decides, and anything else that looks like text is
// plain text. Binary files that match nothing are unsupported.
func Detect(path string) string {
	head := readHead(path, 1024)
	if len(head) == 0 {
		return ""
	}
	if f := byContent(path, head); f != "" {
		return f
	}
	if ext := strings.ToLower(filepath.Ext(path)); byExt[ext] != nil && (!textFormats[ext] || isText(head)) {
		return ext
	}
	if isText(head) {
		return ".txt"
	}
	return ""
}

var byExt = map[string]Func{
	".txt":   builtin(Text),
	".pdf":   PDF,
	".html":  builtin(HTML),
	".htm":   builtin(HTML),
	".xhtml": builtin(HTML),
	".docx":  builtin(DOCX),
	".docm":  builtin(DOCX),
	".xlsx":  builtin(XLSX),
	".xlsm":  builtin(XLSX),
	".pptx":  builtin(PPTX),
	".pptm":  builtin(PPTX),
	".odt":   builtin(ODF),
	".ods":   builtin(ODF),
	".odp":   builtin(ODF),
	".epub":  builtin(EPUB),
	".rtf":   builtin(RTF),
	".eml":   builtin(EML),
	".doc":   command("antiword", "-w", "0"),
	".xls":   command("xls2csv", "-q", "0"),
	".ppt":   command("catppt"),
}

// textFormats are formats whose extension is trusted only for content that is text.
var textFormats = map[string]bool{".txt": true, ".html": true, ".htm": true, ".xhtml": true, ".eml": true, ".rtf": true}

var (
	magicPDF = []byte("%PDF-")
	magicRTF = []byte(`{\rtf`)
	magicZip = []byte("PK\x03\x04")
	magicOLE = []byte("\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1")
)

func byContent(path string, head []byte) string {
	switch {
	case bytes.HasPrefix(head, magicPDF):
		return ".pdf"
	case bytes.HasPrefix(head, magicRTF):
		return ".rtf"
	case bytes.HasPrefix(head, magicZip):
		return zipFormat(path)
	case bytes.HasPrefix(head, magicOLE):
		return oleFormat(path, head)
	case !isText(head):
		return ""
	}
	text := asUTF8(head)
	switch {
	case startsWithField(text) && looksLikeMail(asUTF8(readHead(path, maxMailHeader))):
		return ".eml"
	case strings.HasPrefix(http.DetectContentType(text), "text/html"):
		return ".html"
	}
	return ""
}

// maxMailHeader is how much of a file is searched for a mail header block. Received,
// DKIM and ARC fields often push From well past the first kilobyte.
const maxMailHeader = 64 << 10

// asUTF8 decodes the start of a text file to UTF-8 without a byte order mark, for sniffing.
func asUTF8(head []byte) []byte {
	return []byte(decode(trimPartialRune(head)))
}

func readHead(path string, n int) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, n)
	n, _ = io.ReadFull(f, buf)
	return buf[:n]
}

// isText reports whether head looks like text in a common encoding.
func isText(head []byte) bool {
	return strings.HasPrefix(http.DetectContentType(head), "text/")
}

// zipFormat identifies a zip-based document by the entries it contains.
func zipFormat(path string) string {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return ""
	}
	defer zr.Close()
	for _, f := range zr.File {
		switch f.Name {
		case "word/document.xml":
			return ".docx"
		case "xl/workbook.xml":
			return ".xlsx"
		case "ppt/presentation.xml":
			return ".pptx"
		case "mimetype":
			var mt []byte
			withEntry(f, func(r io.Reader) error {
				mt, err = io.ReadAll(io.LimitReader(r, 128))
				return err
			})
			switch s := string(bytes.TrimSpace(mt)); {
			case strings.HasPrefix(s, "application/vnd.oasis.opendocument.spreadsheet"):
				return ".ods"
			case strings.HasPrefix(s, "application/vnd.oasis.opendocument.presentation"):
				return ".odp"
			case strings.HasPrefix(s, "application/vnd.oasis.opendocument."):
				return ".odt"
			case s == "application/epub+zip":
				return ".epub"
			}
		}
	}
	return ""
}

// oleFormat identifies a legacy Office file by the stream names in the first sector of
// its OLE2 directory, where the main document stream is listed in practice.
func oleFormat(path string, head []byte) string {
	if len(head) < 512 {
		return ""
	}
	shift := binary.LittleEndian.Uint16(head[0x1E:])
	if shift < 9 || shift > 12 {
		return ""
	}
	size := int64(1) << shift
	first := int64(binary.LittleEndian.Uint32(head[0x30:]))
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	dir := make([]byte, size)
	if _, err := f.ReadAt(dir, (first+1)*size); err != nil {
		return ""
	}
	for off := 0; off+128 <= len(dir); off += 128 {
		n := int(binary.LittleEndian.Uint16(dir[off+0x40:]))
		if n < 2 || n > 64 {
			continue
		}
		switch decodeUTF16(dir[off:off+n-2], false) {
		case "WordDocument":
			return ".doc"
		case "Workbook", "Book":
			return ".xls"
		case "PowerPoint Document":
			return ".ppt"
		}
	}
	return ""
}

var mailFields = map[string]bool{
	"from": true, "to": true, "cc": true, "subject": true, "date": true, "message-id": true,
	"received": true, "return-path": true, "delivered-to": true, "mime-version": true,
}

// startsWithField reports whether text starts with something shaped like a header field.
func startsWithField(text []byte) bool {
	line, _, _ := bytes.Cut(text, []byte("\n"))
	_, ok := fieldName(string(line))
	return ok
}

func fieldName(line string) (string, bool) {
	name, _, ok := strings.Cut(line, ":")
	return name, ok && name != "" && !strings.ContainsAny(name, " \t")
}

// looksLikeMail reports whether head starts with an RFC 5322 header block that has a
// From field and at least two other common mail fields.
func looksLikeMail(head []byte) bool {
	lines := strings.Split(string(head), "\n")
	lines = lines[:len(lines)-1] // the last line may be cut off
	known, from := 0, false
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		if l == "" {
			break
		}
		if l[0] == ' ' || l[0] == '\t' {
			if i == 0 {
				return false
			}
			continue // folded continuation of the previous field
		}
		name, ok := fieldName(l)
		if !ok {
			return false
		}
		name = strings.ToLower(name)
		if mailFields[name] {
			known++
		}
		from = from || name == "from"
	}
	return from && known >= 3
}

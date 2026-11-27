package extract

import (
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"
)

// oleFile builds a minimal OLE2 compound file whose directory lists stream.
func oleFile(stream string) string {
	b := make([]byte, 3*512)
	copy(b, magicOLE)
	binary.LittleEndian.PutUint16(b[0x1E:], 9) // 512-byte sectors
	binary.LittleEndian.PutUint32(b[0x30:], 0) // directory starts at sector 0
	for i, name := range []string{"Root Entry", stream} {
		e := b[512+i*128:]
		u := utf16.Encode([]rune(name))
		for j, c := range u {
			binary.LittleEndian.PutUint16(e[2*j:], c)
		}
		binary.LittleEndian.PutUint16(e[0x40:], uint16(2*len(u)+2))
	}
	return string(b)
}

func TestDetect(t *testing.T) {
	const png = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00"
	const mail = "Return-Path: <a@example.com>\r\nReceived: from mx\r\n\tby host\r\nFrom: a@example.com\r\nSubject: hi\r\n\r\nbody\r\n"
	docx := map[string]string{"[Content_Types].xml": "<Types/>", "word/document.xml": "<w:document/>"}
	for _, tc := range []struct {
		name, want string
		path       func(*testing.T) string
	}{
		{"pdf without extension", ".pdf", func(t *testing.T) string { return write(t, "scan", minimalPDF("x")) }},
		{"pdf with wrong extension", ".pdf", func(t *testing.T) string { return write(t, "report.dat", minimalPDF("x")) }},
		{"rtf saved as .doc", ".rtf", func(t *testing.T) string { return write(t, "letter.doc", `{\rtf1 hi}`) }},
		{"docx without extension", ".docx", func(t *testing.T) string { return writeZip(t, "contract", docx) }},
		{"xlsx named .zip", ".xlsx", func(t *testing.T) string {
			return writeZip(t, "book.zip", map[string]string{"xl/workbook.xml": "<workbook/>"})
		}},
		{"pptx", ".pptx", func(t *testing.T) string {
			return writeZip(t, "deck.pptx", map[string]string{"ppt/presentation.xml": "<p/>"})
		}},
		{"ods by mimetype", ".ods", func(t *testing.T) string {
			return writeZip(t, "data", map[string]string{"mimetype": "application/vnd.oasis.opendocument.spreadsheet"})
		}},
		{"odt by mimetype", ".odt", func(t *testing.T) string {
			return writeZip(t, "a.zip", map[string]string{"mimetype": "application/vnd.oasis.opendocument.text"})
		}},
		{"epub by mimetype", ".epub", func(t *testing.T) string {
			return writeZip(t, "book", map[string]string{"mimetype": "application/epub+zip"})
		}},
		{"plain zip", ".zip", func(t *testing.T) string { return writeZip(t, "a.zip", map[string]string{"a.txt": "x"}) }},
		{"zip without markers named .docx falls back to extension", ".docx", func(t *testing.T) string {
			return writeZip(t, "a.docx", map[string]string{"a.txt": "x"})
		}},
		{"legacy word without extension", ".doc", func(t *testing.T) string { return write(t, "old", oleFile("WordDocument")) }},
		{"legacy excel", ".xls", func(t *testing.T) string { return write(t, "a.bin", oleFile("Workbook")) }},
		{"legacy powerpoint", ".ppt", func(t *testing.T) string { return write(t, "a", oleFile("PowerPoint Document")) }},
		{"other OLE file", "", func(t *testing.T) string { return write(t, "a.msg", oleFile("__properties_version1.0")) }},
		{"maildir message", ".eml", func(t *testing.T) string { return write(t, "1700000000.M1P2.host:2,S", mail) }},
		{"html without extension", ".html", func(t *testing.T) string { return write(t, "page", "<!DOCTYPE html><p>hi") }},
		{"html extension, no markup up front", ".htm", func(t *testing.T) string { return write(t, "a.htm", "hello <b>x</b>") }},
		{"too few mail fields", ".txt", func(t *testing.T) string { return write(t, "n.txt", "From: me\nTo: you\n\nhi\n") }},
		{"yaml", ".txt", func(t *testing.T) string { return write(t, "c.yml", "name: x\nkeys: y\n") }},
		{"source file", ".txt", func(t *testing.T) string { return write(t, "main.go", "package main\n") }},
		{"no extension text", ".txt", func(t *testing.T) string { return write(t, "Makefile", "all:\n\tgo build\n") }},
		{"text named .docx falls back to extension", ".docx", func(t *testing.T) string { return write(t, "a.docx", "not a zip") }},
		{"binary named .txt", "", func(t *testing.T) string { return write(t, "image.txt", png) }},
		{"binary named .html", "", func(t *testing.T) string { return write(t, "image.html", png) }},
		{"binary named .csv", "", func(t *testing.T) string { return write(t, "image.csv", png) }},
		{"image", "", func(t *testing.T) string { return write(t, "photo.png", png) }},
		{"empty", "", func(t *testing.T) string { return write(t, "empty.txt", "") }},
	} {
		if got := Detect(tc.path(t)); got != tc.want {
			t.Errorf("%s: Detect = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestMisnamedExtraction(t *testing.T) {
	check(t, write(t, "letter.doc", `{\rtf1\ansi Dear reader\par}`), "Dear reader")
	check(t, writeZip(t, "contract", map[string]string{
		"word/document.xml": `<w:document xmlns:w="w"><w:p><w:r><w:t>Terms apply</w:t></w:r></w:p></w:document>`,
	}), "Terms apply")
}

func TestBOMDoesNotHideFormat(t *testing.T) {
	const bom = "\xEF\xBB\xBF"
	mail := "From: a@example.com\r\nTo: b@example.com\r\nSubject: hi\r\n\r\nbody text\r\n"
	if got := Detect(write(t, "mail", bom+mail)); got != ".eml" {
		t.Errorf("mail with BOM detected as %q", got)
	}
	if got := Detect(write(t, "page", bom+"<!DOCTYPE html><p>hello</p>")); got != ".html" {
		t.Errorf("html with BOM detected as %q", got)
	}
	check(t, write(t, "a.eml", bom+mail), "Subject: hi", "body text")
}

func TestMailWithLongHeaderBlock(t *testing.T) {
	var h strings.Builder
	h.WriteString("Return-Path: <a@example.com>\r\nDelivered-To: b@example.com\r\n")
	for i := range 6 {
		h.WriteString("Received: from mail" + string(rune('a'+i)) + ".example.com (mail.example.com [192.0.2.1])\r\n" +
			"\tby mx.example.net with ESMTPS id abcdefghijkl\r\n\tfor <b@example.com>; Mon, 1 Jan 2024 00:00:00 +0000\r\n")
	}
	if h.Len() <= 1024 {
		t.Fatal("From must start past the first kilobyte")
	}
	h.WriteString("From: a@example.com\r\nTo: b@example.com\r\nSubject: quarterly budget\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		"cXVhcnRlcmx5IGJ1ZGdldCByZXBvcnQ=\r\n") // "quarterly budget report"
	p := write(t, "1700000000.M1P2.host,S=900:2,S", h.String())
	if got := Detect(p); got != ".eml" {
		t.Errorf("Detect = %q", got)
	}
	check(t, p, "quarterly budget report")
}

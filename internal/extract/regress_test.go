package extract

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// fakeTool puts an executable shell script called name first on PATH.
func fakeTool(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestRTFSurrogatePair(t *testing.T) {
	if got := rtfText([]byte(`{\rtf1 smile \u-10179 ?\u-8704 ? end}`)); got != "smile \U0001F600 end" {
		t.Errorf("got %q", got)
	}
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

func TestHTMLEncodings(t *testing.T) {
	u16 := []byte{0xFF, 0xFE}
	for _, r := range "<html><body><p>hello world</p></body></html>" {
		u16 = append(u16, byte(r), 0)
	}
	check(t, write(t, "u16.html", string(u16)), "hello world")
	got := check(t, write(t, "l1.html", "<html><body><p>caf\xe9</p></body></html>"), "café")
	if !utf8.ValidString(got) {
		t.Errorf("invalid UTF-8: %q", got)
	}
}

func TestTruncationKeepsUTF8(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a 64 MiB file")
	}
	var buf bytes.Buffer
	buf.WriteString("café ")
	buf.Write(bytes.Repeat([]byte("a"), maxText-buf.Len()-1))
	buf.WriteString("é more text") // the cap falls inside this é
	got, err := textDoc(fileInput(write(t, "big.txt", buf.String())))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "café") || !utf8.ValidString(got) || strings.Contains(got, "�") {
		t.Errorf("head decoded as %q", got[:8])
	}
}

func TestToolOutputCapped(t *testing.T) {
	fakeTool(t, "pdftotext", "head -c 100000000 /dev/zero | tr '\\0' 'a'")
	got, err := leaves[".pdf"](context.Background(), fileInput(write(t, "x.pdf", "%PDF-1.4\n")))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != maxText {
		t.Errorf("got %d bytes, want the cap of %d", len(got), maxText)
	}
}

func TestToolSilentFailureReported(t *testing.T) {
	fakeTool(t, "catppt", "echo \"$1 is not OLE file or Error\" >&2")
	ppt := command("catppt", "{}")
	if _, err := ppt(context.Background(), fileInput(write(t, "x.ppt", "garbage"))); err == nil || !strings.Contains(err.Error(), "not OLE file") {
		t.Errorf("err = %v", err)
	}
}

func TestToolWarningWithTextSucceeds(t *testing.T) {
	fakeTool(t, "catppt", "echo 'slide text'; echo 'warning: odd record' >&2")
	ppt := command("catppt", "{}")
	if got, err := ppt(context.Background(), fileInput(write(t, "x.ppt", "x"))); err != nil || !strings.Contains(got, "slide text") {
		t.Errorf("got %q, err = %v", got, err)
	}
}

func TestToolErrorReported(t *testing.T) {
	fakeTool(t, "pdftotext", "echo 'Syntax Error: broken xref' >&2; exit 1")
	if _, err := leaves[".pdf"](context.Background(), fileInput(write(t, "x.pdf", "%PDF-1.4\n"))); err == nil || !strings.Contains(err.Error(), "broken xref") {
		t.Errorf("err = %v", err)
	}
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

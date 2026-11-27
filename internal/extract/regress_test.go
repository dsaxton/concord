package extract

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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

func TestHTMLVoidAndUnclosedBlockTags(t *testing.T) {
	var sb strings.Builder
	if err := htmlText(strings.NewReader("<body>alpha<br>beta<p>one<p>two<ul><li>x<li>y</ul></body>"), &sb); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Fields(sb.String()), []string{"alpha", "beta", "one", "two", "x", "y"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestZipTextCapped(t *testing.T) {
	if testing.Short() {
		t.Skip("extracts over 64 MiB of text")
	}
	page := "<p>" + strings.Repeat("word ", 1<<20/5) + "</p>"
	chapters := map[string]string{}
	for i := range 80 {
		chapters[fmt.Sprintf("ch%d.html", i)] = page
	}
	got, err := epub(fileInput(writeZip(t, "book.epub", chapters)))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > maxText || len(got) < maxText/2 {
		t.Errorf("text is %d bytes, want at most %d", len(got), maxText)
	}
}

func TestXLSXSharedStringRepeatCapped(t *testing.T) {
	if testing.Short() {
		t.Skip("extracts over 64 MiB of text")
	}
	var sheet strings.Builder
	sheet.WriteString(`<worksheet><sheetData><row>`)
	for range 100 {
		sheet.WriteString(`<c t="s"><v>0</v></c>`)
	}
	sheet.WriteString(`</row></sheetData></worksheet>`)
	p := writeZip(t, "big.xlsx", map[string]string{
		"xl/sharedStrings.xml":     `<sst><si><t>` + strings.Repeat("cell ", 1<<20/5) + `</t></si></sst>`,
		"xl/worksheets/sheet1.xml": sheet.String(),
	})
	got, err := xlsx(fileInput(p))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > maxText {
		t.Errorf("text is %d bytes, want at most %d", len(got), maxText)
	}
}

func TestRTFDeepNesting(t *testing.T) {
	const n = 100000
	doc := `{\rtf1 before ` + strings.Repeat("{", n) + "deep" + strings.Repeat("}", n) + ` {\fonttbl Arial;} after}`
	if got, want := strings.Fields(rtfText([]byte(doc))), []string{"before", "deep", "after"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	open := []byte(strings.Repeat("{", 1<<22))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	rtfText(open)
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > 16<<20 {
		t.Errorf("4 MiB of '{' allocated %d MiB", n>>20)
	}
}

func TestTarEntryLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a tar of over 100000 entries")
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for i := range maxEntries + 1 {
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf(".junk%d", i), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	zw.Close()
	doc := Extract(context.Background(), write(t, "many.tar.gz", buf.String()))[0]
	if !errors.Is(doc.Err, errEntries) {
		t.Errorf("err = %v, want %v", doc.Err, errEntries)
	}
	if n := strings.Count(doc.Text, "\n") + 1; n > maxEntries {
		t.Errorf("%d names listed, want at most %d", n, maxEntries)
	}
}

func TestInflationLimits(t *testing.T) {
	buf := make([]byte, 16)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&inflation{ctx: ctx, r: strings.NewReader("data")}).Read(buf); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: err = %v", err)
	}
	full := &inflation{ctx: context.Background(), r: strings.NewReader("data"), n: maxInflate}
	if _, err := full.Read(buf); !errors.Is(err, errInflate) {
		t.Errorf("over limit: err = %v", err)
	}
}

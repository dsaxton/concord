package extract

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func write(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeZip(t *testing.T, name string, entries map[string]string) string {
	t.Helper()
	var files []file
	for n, c := range entries {
		files = append(files, file{n, c})
	}
	return write(t, name, zipBytes(t, files...))
}

// check extracts path and requires each of want in the text of the file itself.
func check(t *testing.T, path string, want ...string) string {
	t.Helper()
	if Detect(path) == "" {
		t.Fatalf("%s: unsupported", path)
	}
	doc := Extract(context.Background(), path)[0]
	if doc.Err != nil {
		t.Fatalf("extract %s: %v", path, doc.Err)
	}
	got := doc.Text
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s: text %q lacks %q", filepath.Base(path), got, w)
		}
	}
	return got
}

func TestText(t *testing.T) {
	check(t, write(t, "notes.md", "# Heading\nplain words"), "plain words")
	check(t, write(t, "Makefile", "build:\n\tgo build"), "go build")
	check(t, write(t, "latin1.txt", "caf\xe9"), "café")
	check(t, write(t, "utf16.txt", "\xff\xfeh\x00i\x00"), "hi")
	if Detect(write(t, "blob", "\x00\x01\x02binary")) != "" {
		t.Error("binary file without extension should be unsupported")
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

func TestHTML(t *testing.T) {
	got := check(t, write(t, "page.html",
		`<html><head><title>Title here</title><style>.x{}</style><script>var hidden=1</script></head>
		<body><p>First &amp; second</p><p>third</p></body></html>`),
		"Title here", "First & second", "third")
	if strings.Contains(got, "hidden") || strings.Contains(got, ".x{}") {
		t.Errorf("script or style leaked into %q", got)
	}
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

func TestHTMLVoidAndUnclosedBlockTags(t *testing.T) {
	var sb strings.Builder
	if err := htmlText(strings.NewReader("<body>alpha<br>beta<p>one<p>two<ul><li>x<li>y</ul></body>"), &sb); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Fields(sb.String()), []string{"alpha", "beta", "one", "two", "x", "y"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestDOCX(t *testing.T) {
	check(t, writeZip(t, "a.docx", map[string]string{
		"word/document.xml": `<w:document xmlns:w="w"><w:body>
			<w:p><w:r><w:t>Quarterly</w:t></w:r><w:r><w:t xml:space="preserve"> report</w:t></w:r></w:p>
			<w:p><w:r><w:t>Second paragraph</w:t></w:r></w:p></w:body></w:document>`,
		"word/footer1.xml": `<w:ftr xmlns:w="w"><w:p><w:r><w:t>Confidential</w:t></w:r></w:p></w:ftr>`,
		"word/styles.xml":  `<w:styles xmlns:w="w"><w:t>not content</w:t></w:styles>`,
	}), "Quarterly report\nSecond paragraph", "Confidential")
}

func TestXLSX(t *testing.T) {
	got := check(t, writeZip(t, "a.xlsx", map[string]string{
		"xl/sharedStrings.xml": `<sst><si><t>Revenue</t></si><si><r><t>North</t></r><r><t>east</t></r></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData>
			<row><c r="A1" t="s"><v>0</v></c><c r="B1"><v>1234.5</v></c></row>
			<row><c r="A2" t="s"><v>1</v></c><c r="B2" t="inlineStr"><is><t>inline text</t></is></c>
			<c r="C2"><f>SUM(B1)</f><v>99</v></c></row></sheetData></worksheet>`,
		"xl/worksheets/sheet2.xml": `<worksheet><sheetData><row><c><v>second sheet</v></c></row></sheetData></worksheet>`,
	}), "Revenue\t1234.5", "Northeast\tinline text\t99", "second sheet")
	if strings.Contains(got, "SUM") {
		t.Errorf("formula leaked into %q", got)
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

func TestPPTX(t *testing.T) {
	got := check(t, writeZip(t, "a.pptx", map[string]string{
		"ppt/slides/slide10.xml":          `<p:sld xmlns:a="a" xmlns:p="p"><a:p><a:r><a:t>tenth</a:t></a:r></a:p></p:sld>`,
		"ppt/slides/slide2.xml":           `<p:sld xmlns:a="a" xmlns:p="p"><a:p><a:r><a:t>second</a:t></a:r></a:p></p:sld>`,
		"ppt/notesSlides/notesSlide1.xml": `<p:notes xmlns:a="a" xmlns:p="p"><a:t>speaker note</a:t></p:notes>`,
	}), "tenth", "second", "speaker note")
	if strings.Index(got, "second") > strings.Index(got, "tenth") {
		t.Errorf("slides out of order: %q", got)
	}
}

func TestODF(t *testing.T) {
	check(t, writeZip(t, "a.odt", map[string]string{
		"content.xml": `<office:document-content xmlns:office="o" xmlns:text="t"><office:body><office:text>
			<text:h>Chapter</text:h><text:p>Some<text:s/>body text</text:p></office:text></office:body></office:document-content>`,
	}), "Chapter\n", "Some body text")
}

func TestEPUB(t *testing.T) {
	check(t, writeZip(t, "a.epub", map[string]string{
		"OEBPS/ch1.xhtml": `<html><body><p>Call me Ishmael.</p></body></html>`,
		"OEBPS/style.css": `body { color: red }`,
	}), "Call me Ishmael.")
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

func TestRTF(t *testing.T) {
	got := check(t, write(t, "a.rtf",
		`{\rtf1\ansi{\fonttbl{\f0 Times;}}{\*\generator Word;}{\info{\title Secret}}`+
			"\\f0 Hello \\b bold\\b0  world\\par\nna\\'efve \\u8364? euro \\{braces\\}}"),
		"Hello bold world\n", "naïve € euro {braces}")
	if strings.Contains(got, "Times") || strings.Contains(got, "Secret") || strings.Contains(got, "?") {
		t.Errorf("non-text destination leaked into %q", got)
	}
}

func TestRTFSurrogatePair(t *testing.T) {
	if got := rtfText([]byte(`{\rtf1 smile \u-10179 ?\u-8704 ? end}`)); got != "smile \U0001F600 end" {
		t.Errorf("got %q", got)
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

func TestEML(t *testing.T) {
	got := check(t, write(t, "a.eml", strings.ReplaceAll(`From: Alice <alice@example.com>
To: bob@example.com
Subject: =?UTF-8?Q?Caf=C3=A9_plans?=
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="b1"

--b1
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: quoted-printable

Meet at the caf=C3=A9 at noon.
--b1
Content-Type: text/html; charset=utf-8
Content-Transfer-Encoding: base64

PHA+SFRNTCBib2R5PC9wPg==
--b1
Content-Type: application/octet-stream
Content-Transfer-Encoding: base64

AAECAw==
--b1--
`, "\n", "\r\n")), "Subject: Café plans", "From: Alice", "Meet at the café at noon.", "HTML body")
	if strings.Contains(got, "AAECAw") {
		t.Errorf("binary attachment leaked into %q", got)
	}
}

// minimalPDF builds a one-page PDF showing text, with a correct cross-reference table.
func minimalPDF(text string) string {
	stream := fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", text)
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var b strings.Builder
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.String()
}

func TestPDF(t *testing.T) {
	if _, err := exec.LookPath("pdftotext"); err != nil {
		t.Skip("pdftotext not installed")
	}
	check(t, write(t, "a.pdf", minimalPDF("Hello from a PDF")), "Hello from a PDF")
}

// fakeTool puts an executable shell script called name first on PATH.
func fakeTool(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestToolOutputCapped(t *testing.T) {
	fakeTool(t, "pdftotext", "head -c 100000000 /dev/zero | tr '\\0' 'a'")
	got, err := formats[".pdf"].leaf(context.Background(), fileInput(write(t, "x.pdf", "%PDF-1.4\n")))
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
	if _, err := formats[".pdf"].leaf(context.Background(), fileInput(write(t, "x.pdf", "%PDF-1.4\n"))); err == nil || !strings.Contains(err.Error(), "broken xref") {
		t.Errorf("err = %v", err)
	}
}

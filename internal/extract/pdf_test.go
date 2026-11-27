package extract

import (
	"bytes"
	"compress/zlib"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// pdfPage is a page of a test PDF: a content stream, which can draw text in /F1 and,
// if image is set, the 8-bit grayscale image as /Im1.
type pdfPage struct {
	content string
	image   []byte
	w, h    int
}

// textPage shows text in 12-point Helvetica.
func textPage(text string) pdfPage {
	return pdfPage{content: fmt.Sprintf("BT /F1 12 Tf 72 720 Td (%s) Tj ET", text)}
}

func pdfStream(dict, data string) string {
	return fmt.Sprintf("<< %s/Length %d >>\nstream\n%s\nendstream", dict, len(data), data)
}

// pdfDoc returns a PDF of US Letter pages.
func pdfDoc(pages ...pdfPage) string {
	objs := []string{"<< /Type /Catalog /Pages 2 0 R >>", "", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"}
	var kids []string
	for _, p := range pages {
		n := len(objs) + 1 // the page's object number
		kids = append(kids, fmt.Sprintf("%d 0 R", n))
		res := "/Font << /F1 3 0 R >>"
		if p.image != nil {
			res += fmt.Sprintf(" /XObject << /Im1 %d 0 R >>", n+2)
		}
		objs = append(objs,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents %d 0 R /Resources << %s >> >>", n+1, res),
			pdfStream("", p.content))
		if p.image != nil {
			var z bytes.Buffer
			zw := zlib.NewWriter(&z)
			zw.Write(p.image)
			zw.Close()
			objs = append(objs, pdfStream(fmt.Sprintf(
				"/Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode ",
				p.w, p.h), z.String()))
		}
	}
	objs[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages))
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

func minimalPDF(text string) string { return pdfDoc(textPage(text)) }

// scanPage returns a page holding only an image of text, as a scanner makes.
func scanPage(t *testing.T, text string) pdfPage {
	t.Helper()
	dir := t.TempDir()
	src, img := filepath.Join(dir, "src.pdf"), filepath.Join(dir, "page")
	os.WriteFile(src, []byte(pdfDoc(pdfPage{content: fmt.Sprintf("BT /F1 24 Tf 72 700 Td (%s) Tj ET", text)})), 0o644)
	if out, err := exec.Command("pdftoppm", "-r", "150", "-gray", "-singlefile", src, img).CombinedOutput(); err != nil {
		t.Fatalf("pdftoppm: %v: %s", err, out)
	}
	b, err := os.ReadFile(img + ".pgm") // binary PGM: "P5 width height 255", whitespace, pixels
	if err != nil {
		t.Fatal(err)
	}
	p := pdfPage{content: "q 612 0 0 792 0 0 cm /Im1 Do Q"}
	r := bytes.NewReader(b)
	var magic string
	var maxval int
	if _, err := fmt.Fscan(r, &magic, &p.w, &p.h, &maxval); err != nil || magic != "P5" || maxval != 255 {
		t.Fatalf("pdftoppm made an unexpected image: %q %v", b[:min(len(b), 20)], err)
	}
	p.image = b[len(b)-r.Len()+1:] // after the single whitespace byte ending the header
	if len(p.image) != p.w*p.h {
		t.Fatalf("image has %d bytes, want %dx%d", len(p.image), p.w, p.h)
	}
	return p
}

func needTools(t *testing.T, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skip(n + " not installed")
		}
	}
}

func TestPDF(t *testing.T) {
	needTools(t, "pdftotext")
	check(t, write(t, "a.pdf", minimalPDF("Hello from a PDF")), "Hello from a PDF")
}

func TestPDFScannedPageNeedsOCR(t *testing.T) {
	needTools(t, "pdftotext", "pdftoppm")
	path := write(t, "mixed.pdf", pdfDoc(textPage("Typed cover letter"), scanPage(t, "Scanned Invoice 4217")))
	doc := Extract(context.Background(), path, Options{})[0]
	if doc.Err == nil || !strings.Contains(doc.Err.Error(), "1 of 2 pages have no text") {
		t.Errorf("err = %v, want one of two pages without text", doc.Err)
	}
	if !strings.Contains(doc.Text, "Typed cover letter") {
		t.Errorf("text %q lacks the typed page", doc.Text)
	}
}

func TestPDFScannedPageOCR(t *testing.T) {
	needTools(t, "pdftotext", "pdftoppm", "tesseract")
	path := write(t, "mixed.pdf", pdfDoc(textPage("Typed cover letter"), scanPage(t, "Scanned Invoice 4217")))
	doc := Extract(context.Background(), path, Options{OCR: true})[0]
	if doc.Err != nil {
		t.Fatal(doc.Err)
	}
	for _, w := range []string{"Typed cover letter", "Scanned Invoice 4217"} {
		if !strings.Contains(doc.Text, w) {
			t.Errorf("text %q lacks %q", doc.Text, w)
		}
	}
}

func TestOCRPageLimit(t *testing.T) {
	fakeTool(t, "pdftotext", `awk 'BEGIN { for (i = 0; i < 250; i++) printf "\f" }'`)
	fakeTool(t, "pdftoppm", "exit 0")
	fakeTool(t, "tesseract", `printf '5\t1\t1\t1\t1\t1\t0\t0\t9\t9\t95\tword\n'`)
	text, err := pdf(context.Background(), fileInput(write(t, "x.pdf", "%PDF-1.4\n")), Options{OCR: true})
	if err == nil || !strings.Contains(err.Error(), "only the first 200") {
		t.Errorf("err = %v, want the OCR page limit", err)
	}
	if n := strings.Count(text, "word"); n != maxOCRPages {
		t.Errorf("%d pages read with OCR, want %d", n, maxOCRPages)
	}
}

func TestConfident(t *testing.T) {
	tsv := "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"1\t1\t0\t0\t0\t0\t0\t0\t900\t900\t-1\t\n" +
		"5\t1\t1\t1\t1\t1\t0\t0\t9\t9\t96.5\tInvoice\n" +
		"5\t1\t1\t1\t1\t2\t0\t0\t9\t9\t91\t4217\n" +
		"5\t1\t1\t1\t1\t3\t0\t0\t9\t9\t12\t~%a\n" +
		"5\t1\t1\t1\t2\t1\t0\t0\t9\t9\t88\tTotal\n"
	if got, want := confident(tsv), "Invoice 4217\nTotal"; got != want {
		t.Errorf("confident = %q, want %q", got, want)
	}
}

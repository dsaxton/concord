package extract

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

// maxOCRPages caps how many pages of one PDF are read with OCR, which takes several
// seconds a page.
const maxOCRPages = 200

// minConfidence is the lowest confidence, out of 100, at which a word read with OCR is
// kept. Marks that are not print, such as handwriting, photos and dotted lines, are read
// as low-confidence noise.
const minConfidence = 60

// pdf extracts the text of a PDF with pdftotext. Pages without any text, such as scans,
// are read with OCR if opt.OCR is set; otherwise the document fails with the text it
// has, so that 'index -ocr -retry' reads it later.
func pdf(ctx context.Context, in *input, opt Options) (string, error) {
	path, done, err := in.localPath()
	if err != nil {
		return "", err
	}
	defer done()
	text, err := run(ctx, nil, "pdftotext", "-q", "-enc", "UTF-8", path, "-")
	if err != nil || len(text) >= maxText {
		return text, err
	}
	pages := strings.Split(strings.TrimSuffix(text, "\f"), "\f") // pdftotext ends each page with \f
	var blank []int
	for i, p := range pages {
		if strings.IndexFunc(p, isWordRune) < 0 {
			blank = append(blank, i)
		}
	}
	if len(blank) == 0 {
		return text, nil
	}
	if !opt.OCR {
		return text, fmt.Errorf("%d of %d pages have no text, as in a scan; run 'concord index -ocr -retry' to read them",
			len(blank), len(pages))
	}
	dir, err := os.MkdirTemp("", "concord-ocr-*")
	if err != nil {
		return text, err
	}
	defer os.RemoveAll(dir)
	for _, i := range blank[:min(len(blank), maxOCRPages)] {
		if pages[i], err = ocrPage(ctx, path, i+1, dir); err != nil {
			return strings.Join(pages, "\f"), fmt.Errorf("OCR of page %d: %w", i+1, err)
		}
	}
	text = strings.Join(pages, "\f")
	if len(text) > maxText {
		text = string(trimPartialRune([]byte(text[:maxText])))
	}
	if len(blank) > maxOCRPages {
		return text, fmt.Errorf("%d pages have no text; only the first %d were read with OCR", len(blank), maxOCRPages)
	}
	return text, nil
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// ocrPage reads page n of the PDF at path with OCR, keeping its image in dir.
func ocrPage(ctx context.Context, path string, n int, dir string) (string, error) {
	img := filepath.Join(dir, "page")
	p := strconv.Itoa(n)
	if _, err := run(ctx, nil, "pdftoppm", "-q", "-r", "300", "-gray", "-png", "-singlefile",
		"-f", p, "-l", p, path, img); err != nil {
		return "", err
	}
	// One thread per tesseract: index -j already runs one extraction per CPU.
	tsv, err := run(ctx, []string{"OMP_THREAD_LIMIT=1"}, "tesseract", img+".png", "-", "quiet", "tsv")
	if err != nil {
		return "", err
	}
	return confident(tsv), nil
}

// confident returns the words in tesseract's TSV output whose confidence is at least
// minConfidence, one line of text per line of words.
func confident(tsv string) string {
	var sb strings.Builder
	var line string // block, paragraph and line number of the last word written
	for _, row := range strings.Split(tsv, "\n") {
		// level, page, block, paragraph, line, word, left, top, width, height, conf, text
		f := strings.Split(row, "\t")
		if len(f) != 12 || f[0] != "5" {
			continue // not a word
		}
		conf, err := strconv.ParseFloat(f[10], 64)
		word := strings.TrimSpace(f[11])
		if err != nil || conf < minConfidence || word == "" {
			continue
		}
		if id := strings.Join(f[2:5], "."); id != line {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			line = id
		} else {
			sb.WriteByte(' ')
		}
		sb.WriteString(word)
	}
	return sb.String()
}

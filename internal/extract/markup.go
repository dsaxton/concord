package extract

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// htmlDoc extracts the visible text of an HTML document.
func htmlDoc(in *input) (string, error) {
	f, err := in.open()
	if err != nil {
		return "", err
	}
	defer f.Close()
	var sb strings.Builder
	err = htmlText(f, &sb)
	return sb.String(), err
}

var htmlBlocks = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "tr": true, "td": true, "th": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"title": true, "section": true, "article": true, "pre": true, "blockquote": true,
}

var htmlHidden = map[string]bool{"script": true, "style": true, "noscript": true, "template": true}

// htmlText writes the visible text of the HTML read from r, decoded with decode.
func htmlText(r io.Reader, sb *strings.Builder) error {
	b, err := readCapped(r)
	if err != nil {
		return err
	}
	z := html.NewTokenizer(strings.NewReader(decode(b)))
	hidden := 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			if errors.Is(z.Err(), io.EOF) {
				return nil
			}
			return z.Err()
		case html.StartTagToken:
			// Void and unclosed block tags (<br>, <p>one<p>two) never get an end
			// tag, so the separator is written at the start as well.
			name, _ := z.TagName()
			if htmlHidden[string(name)] {
				hidden++
			}
			if htmlBlocks[string(name)] {
				sb.WriteByte('\n')
			}
		case html.SelfClosingTagToken:
			if name, _ := z.TagName(); htmlBlocks[string(name)] {
				sb.WriteByte('\n')
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			if htmlHidden[string(name)] && hidden > 0 {
				hidden--
			}
			if htmlBlocks[string(name)] {
				sb.WriteByte('\n')
			}
		case html.TextToken:
			if hidden == 0 {
				sb.Write(z.Text())
			}
		}
	}
}

// xmlText writes the character data inside elements named in text (all character
// data if text is nil) and writes seps[name] after each element called name.
func xmlText(r io.Reader, sb *strings.Builder, text map[string]bool, seps map[string]string) error {
	d := xml.NewDecoder(r)
	depth := 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if text[t.Name.Local] {
				depth++
			}
		case xml.EndElement:
			if text[t.Name.Local] {
				depth--
			}
			sb.WriteString(seps[t.Name.Local])
		case xml.CharData:
			if text == nil || depth > 0 {
				sb.Write(t)
			}
		}
	}
}

// zipText runs each on every entry of the zip archive at path whose name matches,
// in natural order (slide2 before slide10).
func zipText(in *input, match *regexp.Regexp, each func(io.Reader, *strings.Builder) error) (string, error) {
	zr, done, err := in.zip()
	if err != nil {
		return "", err
	}
	defer done()
	var sb strings.Builder
	for _, f := range entries(zr, match) {
		if sb.Len() >= maxText {
			break
		}
		if err := withEntry(f, func(r io.Reader) error { return each(r, &sb) }); err != nil {
			return "", fmt.Errorf("%s: %w", f.Name, err)
		}
		sb.WriteByte('\n')
	}
	return capped(&sb), nil
}

// capped returns the text in sb, cut to maxText bytes at a UTF-8 boundary. Each zip
// entry is read within maxText, so this bounds the text of the whole document.
func capped(sb *strings.Builder) string {
	s := sb.String()
	if len(s) > maxText {
		s = string(trimPartialRune([]byte(s[:maxText])))
	}
	return s
}

func entries(zr *zip.Reader, match *regexp.Regexp) []*zip.File {
	var out []*zip.File
	for _, f := range zr.File {
		if match.MatchString(f.Name) {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Name, out[j].Name
		if len(a) != len(b) {
			return len(a) < len(b)
		}
		return a < b
	})
	return out
}

func withEntry(f *zip.File, fn func(io.Reader) error) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	return fn(io.LimitReader(rc, maxText))
}

var (
	docxParts = regexp.MustCompile(`^word/(document|footnotes|endnotes|header\d*|footer\d*)\.xml$`)
	pptxParts = regexp.MustCompile(`^ppt/(slides/slide|notesSlides/notesSlide)\d+\.xml$`)
	odfParts  = regexp.MustCompile(`^content\.xml$`)
	epubParts = regexp.MustCompile(`(?i)\.x?html?$`)

	ooxmlText = map[string]bool{"t": true}
	docxSeps  = map[string]string{"p": "\n", "tab": "\t", "br": "\n"}
	pptxSeps  = map[string]string{"p": "\n", "br": "\n"}
	odfSeps   = map[string]string{
		"p": "\n", "h": "\n", "line-break": "\n", "s": " ", "tab": "\t",
		"table-cell": "\t", "table-row": "\n",
	}
)

// docx extracts the text of a Word document, including headers, footers and notes.
func docx(in *input) (string, error) {
	return zipText(in, docxParts, func(r io.Reader, sb *strings.Builder) error {
		return xmlText(r, sb, ooxmlText, docxSeps)
	})
}

// pptx extracts the text of a PowerPoint presentation's slides and speaker notes.
func pptx(in *input) (string, error) {
	return zipText(in, pptxParts, func(r io.Reader, sb *strings.Builder) error {
		return xmlText(r, sb, ooxmlText, pptxSeps)
	})
}

// odf extracts the text of an OpenDocument text, spreadsheet or presentation file.
func odf(in *input) (string, error) {
	return zipText(in, odfParts, func(r io.Reader, sb *strings.Builder) error {
		return xmlText(r, sb, nil, odfSeps)
	})
}

// epub extracts the text of an EPUB book's HTML content.
func epub(in *input) (string, error) {
	return zipText(in, epubParts, htmlText)
}

var xlsxSheets = regexp.MustCompile(`^xl/worksheets/sheet\d+\.xml$`)

// xlsx extracts the cell values of every sheet in an Excel workbook, one row per line.
func xlsx(in *input) (string, error) {
	zr, done, err := in.zip()
	if err != nil {
		return "", err
	}
	defer done()
	shared, err := sharedStrings(zr)
	if err != nil {
		return "", fmt.Errorf("shared strings: %w", err)
	}
	var sb strings.Builder
	for _, f := range entries(zr, xlsxSheets) {
		if sb.Len() >= maxText {
			break
		}
		if err := withEntry(f, func(r io.Reader) error { return sheetText(r, shared, &sb) }); err != nil {
			return "", fmt.Errorf("%s: %w", f.Name, err)
		}
		sb.WriteByte('\n')
	}
	return capped(&sb), nil
}

// sharedStrings reads the workbook's string table, which cells of type "s" index into.
func sharedStrings(zr *zip.Reader) ([]string, error) {
	f, err := zr.Open("xl/sharedStrings.xml")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d := xml.NewDecoder(io.LimitReader(f, maxText))
	var out []string
	var cur strings.Builder
	inText, phonetic := false, 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				cur.Reset()
			case "t":
				inText = true
			case "rPh":
				phonetic++
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "si":
				out = append(out, cur.String())
			case "t":
				inText = false
			case "rPh":
				phonetic--
			}
		case xml.CharData:
			if inText && phonetic == 0 {
				cur.Write(t)
			}
		}
	}
}

func sheetText(r io.Reader, shared []string, sb *strings.Builder) error {
	d := xml.NewDecoder(r)
	var typ string
	var val strings.Builder
	inVal := false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "c":
				typ = ""
				for _, a := range t.Attr {
					if a.Name.Local == "t" {
						typ = a.Value
					}
				}
				val.Reset()
			case "v", "t":
				inVal = true
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v", "t":
				inVal = false
			case "c":
				s := val.String()
				if typ == "s" {
					if i, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && i >= 0 && i < len(shared) {
						s = shared[i]
					}
				}
				if s != "" {
					sb.WriteString(s)
					sb.WriteByte('\t')
				}
				if sb.Len() >= maxText { // cells repeating a long shared string
					return nil
				}
			case "row":
				sb.WriteByte('\n')
			}
		case xml.CharData:
			if inVal {
				val.Write(t)
			}
		}
	}
}

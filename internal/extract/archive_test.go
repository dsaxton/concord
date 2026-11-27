package extract

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type file struct{ name, body string }

func zipBytes(t *testing.T, files ...file) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f.name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(f.body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func tarBytes(t *testing.T, files ...file) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "./docs/", Typeflag: tar.TypeDir, Mode: 0o755})
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(f.body))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func gzipBytes(s string) string {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(s))
	zw.Close()
	return buf.String()
}

func docxBytes(t *testing.T, text string) string {
	return zipBytes(t, file{"word/document.xml",
		`<w:document xmlns:w="w"><w:p><w:r><w:t>` + text + `</w:t></w:r></w:p></w:document>`})
}

// extractAll returns the text of each document by member, failing on unexpected errors.
func extractAll(t *testing.T, path string) map[string]Doc {
	t.Helper()
	docs := Extract(context.Background(), path, Options{})
	if docs[0].Member != "" {
		t.Fatalf("first document is %q, want the file itself", docs[0].Member)
	}
	out := map[string]Doc{}
	for _, d := range docs {
		if _, dup := out[d.Member]; dup {
			t.Errorf("duplicate member %q", d.Member)
		}
		out[d.Member] = d
	}
	return out
}

func wantText(t *testing.T, docs map[string]Doc, member, want string) {
	t.Helper()
	d, ok := docs[member]
	switch {
	case !ok:
		t.Errorf("no document %q; have %v", member, keys(docs))
	case d.Err != nil:
		t.Errorf("%q: %v", member, d.Err)
	case !strings.Contains(d.Text, want):
		t.Errorf("%q: text %q lacks %q", member, d.Text, want)
	}
}

func keys(m map[string]Doc) []string { return slices.Collect(maps.Keys(m)) }

func TestZipArchive(t *testing.T) {
	inner := zipBytes(t, file{"deep.txt", "nested words"})
	p := write(t, "bundle.zip", zipBytes(t,
		file{"notes.txt", "plain words"},
		file{"reports/q3.docx", docxBytes(t, "quarterly figures")},
		file{"scan.pdf", minimalPDF("pdf inside zip")},
		file{"inner.zip", inner},
		file{"photo.png", "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"},
		file{"__MACOSX/._notes.txt", "resource fork junk"},
		file{".hidden.txt", "hidden words"},
		file{"bad.docx", "not a zip"},
	))
	docs := extractAll(t, p)
	wantText(t, docs, "", "reports/q3.docx")
	wantText(t, docs, "", "photo.png") // unreadable members are listed by name
	wantText(t, docs, "notes.txt", "plain words")
	wantText(t, docs, "reports/q3.docx", "quarterly figures")
	wantText(t, docs, "inner.zip!/deep.txt", "nested words")
	if _, err := exec.LookPath("pdftotext"); err == nil {
		wantText(t, docs, "scan.pdf", "pdf inside zip") // external tool on a temporary copy
	}
	for _, m := range []string{"photo.png", "__MACOSX/._notes.txt", ".hidden.txt"} {
		if _, ok := docs[m]; ok {
			t.Errorf("%q should not be a document", m)
		}
	}
	if d := docs["bad.docx"]; d.Err == nil {
		t.Errorf("bad.docx: want an extraction error, got %+v", d)
	}
}

func TestTarAndCompression(t *testing.T) {
	tarball := tarBytes(t, file{"./docs/a.txt", "tar words"}, file{"./docs/b.html", "<p>html words</p>"})
	for _, name := range []string{"a.tar", "a.tar.gz", "a.tgz", "noext"} {
		content := tarball
		if name != "a.tar" {
			content = gzipBytes(tarball)
		}
		docs := extractAll(t, write(t, name, content))
		wantText(t, docs, "docs/a.txt", "tar words")
		wantText(t, docs, "docs/b.html", "html words")
	}
	docs := extractAll(t, write(t, "report.txt.gz", gzipBytes("compressed words")))
	if len(docs) != 1 {
		t.Errorf("a compressed document should be the file itself: %v", keys(docs))
	}
	wantText(t, docs, "", "compressed words")
}

func TestBzip2(t *testing.T) {
	if _, err := exec.LookPath("bzip2"); err != nil {
		t.Skip("bzip2 not installed")
	}
	p := write(t, "a.tar", tarBytes(t, file{"x.txt", "bzipped words"}))
	if out, err := exec.Command("bzip2", p).CombinedOutput(); err != nil {
		t.Fatalf("bzip2: %v %s", err, out)
	}
	wantText(t, extractAll(t, p+".bz2"), "x.txt", "bzipped words")
}

func TestEmailAttachments(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	msg := strings.ReplaceAll(`From: a@example.com
To: b@example.com
Subject: figures
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="b1"

--b1
Content-Type: text/plain

See attached.
--b1
Content-Type: application/vnd.openxmlformats-officedocument.wordprocessingml.document; name="q3.docx"
Content-Disposition: attachment; filename="q3.docx"
Content-Transfer-Encoding: base64

`+b64(docxBytes(t, "attached figures"))+`
--b1
Content-Type: application/zip
Content-Disposition: attachment; filename="=?UTF-8?Q?r=C3=A9sum=C3=A9s.zip?="
Content-Transfer-Encoding: base64

`+b64(zipBytes(t, file{"cv.txt", "zipped resume"}))+`
--b1--
`, "\n", "\r\n")
	docs := extractAll(t, write(t, "msg.eml", msg))
	wantText(t, docs, "", "See attached.")
	wantText(t, docs, "q3.docx", "attached figures")
	wantText(t, docs, "résumés.zip!/cv.txt", "zipped resume")
	if strings.Contains(docs[""].Text, "UEsDB") { // base64 of a zip signature
		t.Error("attachment bytes leaked into the message text")
	}
}

func TestNestingLimit(t *testing.T) {
	content := zipBytes(t, file{"bottom.txt", "deepest"})
	for i := range maxDepth + 1 {
		content = zipBytes(t, file{fmt.Sprintf("level%d.zip", i), content})
	}
	var tooDeep bool
	for _, d := range Extract(context.Background(), write(t, "top.zip", content), Options{}) {
		if strings.HasSuffix(d.Member, "bottom.txt") {
			t.Errorf("read past the nesting limit: %q", d.Member)
		}
		tooDeep = tooDeep || d.Err == errTooDeep
	}
	if !tooDeep {
		t.Error("no document reports the nesting limit")
	}
}

func TestMemberLimit(t *testing.T) {
	var files []file
	for i := range maxMembers + 5 {
		files = append(files, file{fmt.Sprintf("f%d.txt", i), "x"})
	}
	docs := Extract(context.Background(), write(t, "many.zip", zipBytes(t, files...)), Options{})
	if docs[0].Err != errLimit {
		t.Errorf("archive error = %v, want the member limit", docs[0].Err)
	}
	if n := len(docs) - 1; n != maxMembers {
		t.Errorf("%d members read, want %d", n, maxMembers)
	}
}

func TestDuplicateMemberNames(t *testing.T) {
	docs := extractAll(t, write(t, "dup.zip", zipBytes(t, file{"a.txt", "first"}, file{"a.txt", "second"})))
	wantText(t, docs, "a.txt", "first")
	wantText(t, docs, "a.txt (2)", "second")
}

func TestUncompressedName(t *testing.T) {
	for in, want := range map[string]string{
		"a.pdf.gz": "a.pdf", "b.tgz": "b.tar", "c.tar.bz2": "c.tar", "d.TBZ2": "d.tar", "e": "e",
		filepath.Join("dir", "f.gzip"): filepath.Join("dir", "f"),
	} {
		if got := uncompressedName(in); got != want {
			t.Errorf("uncompressedName(%q) = %q, want %q", in, got, want)
		}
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
	doc := Extract(context.Background(), write(t, "many.tar.gz", buf.String()), Options{})[0]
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

func TestArchiveNamesCapped(t *testing.T) {
	if testing.Short() {
		t.Skip("lists over 64 MiB of entry names")
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	long := strings.Repeat("n", 512<<10) // a PAX long name
	for i := range 2 * maxText / len(long) {
		if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("%s%d", long, i), Mode: 0o644, Format: tar.FormatPAX}); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	zw.Close()
	doc := Extract(context.Background(), write(t, "names.tar.gz", buf.String()), Options{})[0]
	if doc.Err != nil {
		t.Fatal(doc.Err)
	}
	if n := len(doc.Text); n > maxText || n < maxText-2*len(long) {
		t.Errorf("listed %d bytes of names, want just under the cap of %d", n, maxText)
	}
}

func TestFileTextLimit(t *testing.T) {
	defer func(n int64) { maxFileText = n }(maxFileText)
	maxFileText = 250
	path := write(t, "docs.zip", zipBytes(t,
		file{"a.txt", strings.Repeat("a", 100)},
		file{"b.txt", strings.Repeat("b", 100)},
		file{"c.txt", strings.Repeat("c", 100)}))
	docs := Extract(context.Background(), path, Options{})
	total := 0
	for _, d := range docs {
		total += len(d.Text)
	}
	if total > 250 {
		t.Errorf("%d bytes of text from one file, want at most 250", total)
	}
	if !errors.Is(docs[3].Err, errText) || len(docs[3].Text) != 50 {
		t.Errorf("c.txt: %d bytes, err %v; want 50 bytes and %v", len(docs[3].Text), docs[3].Err, errText)
	}
	if !errors.Is(docs[0].Err, errText) {
		t.Errorf("zip err = %v, want %v for its names beyond the limit", docs[0].Err, errText)
	}
}

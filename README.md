# concord

A minimal full-text search CLI for local files.
It extracts text from your documents into a SQLite FTS5 index and searches it with
stemming, ranking and highlighted snippets.

## Install

```sh
go install github.com/dsaxton/concord@latest
```

concord is pure Go (no cgo). PDF and legacy Office formats are read with
standard external tools; install the ones you need:

```sh
sudo apt install poppler-utils antiword catdoc tesseract-ocr
# pdftotext and pdftoppm, antiword, xls2csv and catppt, tesseract (for -ocr)
```

## Usage

```sh
concord index ~/Documents ~/notes     # index new/changed files, drop deleted ones
concord search quarterly revenue      # files containing every word
concord search 'budg*'                # prefix match
concord search -raw '"exact phrase" OR (alpha NOT beta)'   # FTS5 query syntax
concord stats -failed                 # index size and files that could not be read
concord forget ~/old-notes            # remove a folder from the index
concord help search                   # full help for a command
concord help formats                  # file types, and which external tools are installed
```

Re-running `index` is incremental: only files whose size or modification time changed
are re-extracted, and indexed files under the given paths that no longer exist are
removed. Files outside the given paths are left alone, so different directories can be
refreshed on different schedules (for example from cron). Files that still exist but are
skipped on a run (hidden files without `-hidden`, files over `-max-size`, or anything in a
directory that can't be read) keep what was indexed for them before. Interrupting a run
with Ctrl-C keeps the work done so far and removes nothing.

Files moved or renamed along with their folder keep their indexed text, so renaming a
folder and indexing its new path does not extract (or OCR) everything again: a new file
whose name, size and modification time match an indexed file that no longer exists is
taken to be that file, wherever it was. If a folder moves outside the paths you index,
or you stop wanting it searched, `concord forget <path>` removes it from the index
whether or not it still exists.

Words are stemmed (`jumping` finds `jumps`) and accents ignored (`cafe` finds `café`).
File names are indexed too and weigh more than body text in ranking.

The index is stored at `$CONCORD_DB`, defaulting to `$XDG_DATA_HOME/concord/index.db`
(`~/.local/share/concord/index.db`); `-db` overrides both.

### index flags

| flag | default | meaning |
| --- | --- | --- |
| `-hidden` | off | include dot-files and dot-directories |
| `-max-size` | 100 | skip files larger than this many MB (0: no limit) |
| `-retry` | off | re-extract unchanged files that failed before, e.g. after installing `pdftotext` |
| `-ocr` | off | read PDF pages that have no text, such as scans, with OCR |
| `-j` | CPUs | concurrent extractions |
| `-v` | off | print each indexed file |

### Scanned PDFs

PDF pages without text, such as scans, are read with OCR (`pdftoppm` and `tesseract`)
when `-ocr` is given. OCR takes several seconds a page, so without `-ocr` such a PDF is
indexed with the text it has and listed by `stats -failed`, and
`concord index -ocr -retry <paths>` reads it later. Up to 200 pages of one PDF are read,
and words the OCR is unsure of are left out, which drops most of what it makes of
handwriting and photos.

## Formats

| format | usual extensions | how |
| --- | --- | --- |
| Plain text, source code, CSV, JSON, … | any | built in; UTF-8, UTF-16 with BOM, Latin-1 |
| HTML | `.html .htm .xhtml` | built in |
| PDF | `.pdf` | `pdftotext`; scanned pages with `-ocr` (`pdftoppm`, `tesseract`) |
| Word | `.docx .docm` | built in (body, headers, footers, notes) |
| Excel | `.xlsx .xlsm` | built in (all sheets, one row per line) |
| PowerPoint | `.pptx .pptm` | built in (slides and speaker notes) |
| OpenDocument | `.odt .ods .odp` | built in |
| EPUB | `.epub` | built in |
| RTF | `.rtf` | built in |
| Email | `.eml`, Maildir files | built in (headers, text and HTML parts, attached messages) |
| Legacy Office | `.doc .xls .ppt` | `antiword`, `xls2csv`, `catppt` |

## Archives and attachments

Zip and tar archives are opened and every supported file inside is indexed as its own
result, shown after the archive with `!/`. gzip and bzip2 compression is undone first, so
`.tar.gz`, `.tgz`, `.tar.bz2` and single compressed documents such as `report.pdf.gz`
work too. Email attachments are indexed the same way, and nesting is followed:

```
reports.zip!/2024/q3.docx
backup.tar.gz!/notes/plan.md
1700000000.M1.host:2,S!/invoice.pdf
bundle.zip!/old/inner.zip!/budget.txt
```

An archive's own text is the list of its file names, so files inside that cannot be read
(images, unknown types) are still found by name. Members are re-indexed whenever the
archive changes and removed with it. Hidden files and `__MACOSX` folders inside archives
are ignored. Limits per file guard against archive bombs: 5 levels of nesting, 10,000
members, 64 MiB per member and 1 GiB in total, 100,000 entries listed, 4 GiB
decompressed from one gzip or bzip2 stream, and 1 GiB of text from all its documents.

File types are identified by content, so misnamed files and files without an extension
(such as Maildir messages) are handled:

- PDF and RTF by their signatures.
- gzip, bzip2 and tar by their signatures.
- Zip containers by what they hold: `word/`, `xl/` or `ppt/` parts for Office Open XML, and
  the `mimetype` entry for OpenDocument and EPUB. Without those, a document extension
  (`.docx`, `.odt`, …) decides, and any other zip is an archive.
- OLE2 compound files by their main stream (`WordDocument`, `Workbook`,
  `PowerPoint Document`). Other OLE2 files (MSI, Outlook `.msg`) are skipped.
- Email by a header block with `From` and other common mail fields.
- HTML by its markup.

When the content is inconclusive, a supported extension decides, except that text formats
(`.txt`, `.html`, `.eml`, …) are never trusted for binary content. Anything else that looks
like text is indexed as plain text; other binary files are skipped.
A document whose extraction fails is still findable by name; `stats -failed` lists the
errors.

## Not supported

Symlinks are not followed. 7z, rar and xz files and mbox mailboxes are not unpacked,
image files are not OCRed (scanned PDFs are, with `-ocr`), and there is no GUI or
filesystem watcher.

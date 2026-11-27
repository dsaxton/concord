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
sudo apt install poppler-utils antiword catdoc   # pdftotext, antiword, xls2csv + catppt
```

## Usage

```sh
concord index ~/Documents ~/notes     # index new/changed files, drop deleted ones
concord search quarterly revenue      # files containing every word
concord search 'budg*'                # prefix match
concord search -raw '"exact phrase" OR (alpha NOT beta)'   # FTS5 query syntax
concord stats -failed                 # index size and files that could not be read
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
| `-j` | CPUs | concurrent extractions |
| `-v` | off | print each indexed file |

## Formats

| format | usual extensions | how |
| --- | --- | --- |
| Plain text, source code, CSV, JSON, … | any | built in; UTF-8, UTF-16 with BOM, Latin-1 |
| HTML | `.html .htm .xhtml` | built in |
| PDF | `.pdf` | `pdftotext` |
| Word | `.docx .docm` | built in (body, headers, footers, notes) |
| Excel | `.xlsx .xlsm` | built in (all sheets, one row per line) |
| PowerPoint | `.pptx .pptm` | built in (slides and speaker notes) |
| OpenDocument | `.odt .ods .odp` | built in |
| EPUB | `.epub` | built in |
| RTF | `.rtf` | built in |
| Email | `.eml` | built in (headers, text and HTML parts, attached messages) |
| Legacy Office | `.doc .xls .ppt` | `antiword`, `xls2csv`, `catppt` |

File types are identified by content, so misnamed files and files without an extension
(such as Maildir messages) are handled:

- PDF and RTF by their signatures.
- Zip containers by what they hold: `word/`, `xl/` or `ppt/` parts for Office Open XML, and
  the `mimetype` entry for OpenDocument and EPUB. Other zips are skipped.
- OLE2 compound files by their main stream (`WordDocument`, `Workbook`,
  `PowerPoint Document`). Other OLE2 files (MSI, Outlook `.msg`) are skipped.
- Email by a header block with `From` and other common mail fields.
- HTML by its markup.

When the content is inconclusive, a supported extension decides, except that text formats
(`.txt`, `.html`, `.eml`, …) are never trusted for binary content. Anything else that looks
like text is indexed as plain text; other binary files are skipped.
A file whose extraction fails is still findable by name; `stats -failed` lists the errors.

## Not supported

Symlinks are not followed. Archives (zip, tar) and mailboxes (mbox, Maildir) are not
unpacked, images are not OCRed, and there is no GUI or filesystem watcher.

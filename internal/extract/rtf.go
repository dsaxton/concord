package extract

import (
	"strconv"
	"strings"
	"unicode/utf16"
)

// rtfDoc extracts the text of a Rich Text Format document.
func rtfDoc(in *input) (string, error) {
	b, err := in.readAll()
	if err != nil {
		return "", err
	}
	return rtfText(b), nil
}

// rtfSkip lists destinations whose contents are not document text.
var rtfSkip = map[string]bool{
	"fonttbl": true, "colortbl": true, "stylesheet": true, "info": true, "pict": true,
	"object": true, "themedata": true, "datastore": true, "latentstyles": true,
	"listtable": true, "listoverridetable": true, "rsidtbl": true, "generator": true,
	"filetbl": true, "revtbl": true, "xmlnstbl": true, "colorschememapping": true,
}

type rtfGroup struct {
	skip bool
	uc   int // characters to skip after a \u escape
}

// rtfMaxDepth bounds the group stack. Groups nested deeper share the state of the
// deepest tracked group, so a run of '{' cannot grow memory with the input.
const rtfMaxDepth = 1024

func rtfText(b []byte) string {
	var sb strings.Builder
	stack := []rtfGroup{{uc: 1}}
	excess := 0   // open groups nested beyond rtfMaxDepth
	pending := 0  // fallback characters still to skip after a \u escape
	var high rune // high surrogate from a \u escape, awaiting its low half
	emit := func(r rune) {
		if pending > 0 {
			pending--
			return
		}
		if !stack[len(stack)-1].skip {
			sb.WriteRune(r)
		}
	}
	for i := 0; i < len(b); {
		top := &stack[len(stack)-1]
		switch c := b[i]; c {
		case '{':
			if len(stack) < rtfMaxDepth {
				stack = append(stack, *top)
			} else {
				excess++
			}
			i++
		case '}':
			switch {
			case excess > 0:
				excess--
			case len(stack) > 1:
				stack = stack[:len(stack)-1]
			}
			i++
		case '\r', '\n':
			i++
		case '\\':
			i++
			if i >= len(b) {
				break
			}
			switch c := b[i]; {
			case c == '\'':
				if i+2 < len(b) {
					if v, err := strconv.ParseUint(string(b[i+1:i+3]), 16, 8); err == nil {
						emit(rune(v))
					}
				}
				i += 3
			case isASCIILetter(c):
				start := i
				for i < len(b) && isASCIILetter(b[i]) {
					i++
				}
				word := string(b[start:i])
				pstart := i
				if i < len(b) && b[i] == '-' {
					i++
				}
				for i < len(b) && b[i] >= '0' && b[i] <= '9' {
					i++
				}
				param, hasParam := 0, i > pstart
				if hasParam {
					param, _ = strconv.Atoi(string(b[pstart:i]))
				}
				if i < len(b) && b[i] == ' ' {
					i++
				}
				switch {
				case rtfSkip[word]:
					top.skip = true
				case word == "par" || word == "line" || word == "row" || word == "sect" || word == "page":
					pending = 0
					emit('\n')
				case word == "tab" || word == "cell":
					pending = 0
					emit('\t')
				case word == "uc" && hasParam:
					top.uc = param
				case word == "u" && hasParam:
					if param < 0 {
						param += 65536
					}
					pending = 0
					switch r := rune(param); {
					case r >= 0xD800 && r < 0xDC00:
						high = r
					case r >= 0xDC00 && r < 0xE000:
						if high != 0 {
							emit(utf16.DecodeRune(high, r))
						}
						high = 0
					default:
						high = 0
						emit(r)
					}
					pending = top.uc
				}
			case c == '*':
				top.skip = true
				i++
			case c == '~':
				emit(' ')
				i++
			case c == '_':
				emit('-')
				i++
			case c == '\r' || c == '\n':
				emit('\n')
				i++
			default: // \\, \{, \} and other escaped symbols
				if c == '\\' || c == '{' || c == '}' {
					emit(rune(c))
				}
				i++
			}
		default:
			emit(rune(c))
			i++
		}
	}
	return sb.String()
}

func isASCIILetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

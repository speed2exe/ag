package render

import (
	"strings"
	"unicode/utf8"
)

// sanitizeTerminal strips ANSI/OSC/CSI/DCS escape sequences and dangerous C0/C1
// control characters from untrusted LLM/tool text while preserving newlines,
// tabs, and printable runes.
func sanitizeTerminal(s string) string { return sanitizeANSI(s, false) }

// sanitizeRenderedANSI strips non-SGR escape sequences (OSC, DCS, APC, PM, SOS,
// non-SGR CSI, 2-byte/nF ESC sequences, bare ESC, and C1 escape sequences) and
// C0/C1 control characters (except '\n' and '\t') from rendered ANSI output,
// while preserving valid SGR CSI sequences (\x1b[[0-9;:]*m).
func sanitizeRenderedANSI(s string) string { return sanitizeANSI(s, true) }

// decodeByteOrRune decodes the UTF-8 rune at s[i:], preserving invalid raw
// single bytes (0x80..0x9f) as their byte value so raw C1 controls are caught.
func decodeByteOrRune(s string, i int) (rune, int) {
	r, size := utf8.DecodeRuneInString(s[i:])
	if r == utf8.RuneError && size == 1 {
		return rune(s[i]), 1
	}
	return r, size
}

func sanitizeANSI(s string, keepSGR bool) string {
	var b strings.Builder
	last := 0
	drop := func(start, end int) {
		if last == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:start])
		last = end
	}

	for i := 0; i < len(s); {
		c := s[i]
		var (
			code rune
			body int
		)
		switch {
		case c == '\x1b':
			if i+1 < len(s) {
				code = rune(s[i+1])
			}
			body = i + 2
		case c < 0x80:
			if (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f {
				drop(i, i+1)
			}
			i++
			continue
		default:
			r, size := decodeByteOrRune(s, i)
			if r < 0x80 || r > 0x9f {
				i += size
				continue
			}
			// Map C1 controls (0x80..0x9f) onto their 7-bit ESC+Fe equivalents (0x40..0x5f).
			code = r - 0x40
			body = i + size
		}

		var end int
		switch code {
		case '[': // CSI (7-bit or C1 0x9b); only 7-bit SGR is preserved when keepSGR is true.
			var isSGR bool
			end, isSGR = scanCSI(s, body)
			if keepSGR && c == '\x1b' && isSGR {
				i = end
				continue
			}
		case ']': // OSC (7-bit or C1 0x9d)
			end = skipStringEscape(s, body, true)
		case 'P', 'X', '^', '_': // DCS, SOS, PM, APC (7-bit or C1 0x90/0x98/0x9e/0x9f)
			end = skipStringEscape(s, body, false)
		default:
			if c == '\x1b' {
				// 2-byte / nF ESC sequence (intermediate 0x20..0x2f + final 0x30..0x7e) or bare ESC.
				end = i + 1
				for end < len(s) && s[end] >= 0x20 && s[end] <= 0x2f {
					end++
				}
				if end < len(s) && s[end] >= 0x30 && s[end] <= 0x7e {
					end++
				}
			} else {
				end = body
			}
		}
		drop(i, end)
		i = end
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func scanCSI(s string, start int) (end int, isSGR bool) {
	j := start
	validSGR := true
	for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
		if !((s[j] >= '0' && s[j] <= '9') || s[j] == ';' || s[j] == ':') {
			validSGR = false
		}
		j++
	}
	for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
		validSGR = false
		j++
	}
	if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
		return j + 1, validSGR && s[j] == 'm'
	}
	return j, false
}

func skipStringEscape(s string, i int, allowBEL bool) int {
	for i < len(s) {
		c := s[i]
		if (allowBEL && c == '\x07') || c == 0x18 || c == 0x1a { // BEL, CAN, SUB
			return i + 1
		}
		if c == '\x1b' {
			if i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
			return i
		}
		if c >= 0x80 {
			r, size := decodeByteOrRune(s, i)
			if r == 0x9c { // UTF-8 C1 ST (U+009C) or raw C1 ST
				return i + size
			}
			i += size
			continue
		}
		i++
	}
	return len(s)
}

package render

import (
	"strings"
	"unicode/utf8"
)

// sanitizeTerminal strips ANSI/OSC/CSI/DCS escape sequences and dangerous C0/C1
// control characters from untrusted LLM/tool text while preserving newlines,
// tabs, and printable runes.
func sanitizeTerminal(s string) string {
	return sanitizeANSI(s, false)
}

// sanitizeRenderedANSI strips non-SGR escape sequences (OSC, DCS, APC, PM, SOS,
// non-SGR CSI, 2-byte/nF ESC sequences, bare ESC, and C1 escape sequences) and
// C0/C1 control characters (except '\n' and '\t') from rendered ANSI output,
// while preserving valid SGR CSI sequences (\x1b[[0-9;:]*m).
func sanitizeRenderedANSI(s string) string {
	return sanitizeANSI(s, true)
}

func sanitizeANSI(s string, keepSGR bool) string {
	var b strings.Builder
	modified := false
	last := 0
	drop := func(start, end int) {
		if !modified {
			modified = true
			b.Grow(len(s))
		}
		b.WriteString(s[last:start])
		last = end
	}

	for i := 0; i < len(s); {
		c := s[i]
		if c == '\x1b' {
			if i+1 >= len(s) {
				drop(i, i+1)
				i++
				continue
			}
			var end int
			switch s[i+1] {
			case '[':
				// CSI: preserve only valid SGR (\x1b[[0-9;:]*m) when keepSGR is true.
				var isSGR bool
				end, isSGR = scanCSI(s, i+2)
				if keepSGR && isSGR {
					i = end
					continue
				}
			case ']':
				// OSC: terminated by BEL (\x07), ST (\x1b\\), C1 ST (\u009c), CAN/SUB, or ESC.
				end = skipStringEscape(s, i+2, true)
			case 'P', 'X', '^', '_':
				// DCS, SOS, PM, APC: terminated by ST (\x1b\\), C1 ST (\u009c), CAN/SUB, or ESC.
				end = skipStringEscape(s, i+2, false)
			default:
				// 2-byte / nF ESC sequence (intermediate 0x20..0x2f + final 0x30..0x7e) or bare ESC.
				end = i + 1
				for end < len(s) && s[end] >= 0x20 && s[end] <= 0x2f {
					end++
				}
				if end < len(s) && s[end] >= 0x30 && s[end] <= 0x7e {
					end++
				}
			}
			drop(i, end)
			i = end
			continue
		}
		if c < 0x20 {
			if c != '\n' && c != '\t' {
				drop(i, i+1)
			}
			i++
			continue
		}
		if c == 0x7f {
			drop(i, i+1)
			i++
			continue
		}
		if c < 0x80 {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			r = rune(c)
		}
		if r >= 0x80 && r <= 0x9f {
			var end int
			switch r {
			case 0x9b: // C1 CSI
				end, _ = scanCSI(s, i+size)
			case 0x9d: // C1 OSC
				end = skipStringEscape(s, i+size, true)
			case 0x90, 0x98, 0x9e, 0x9f: // C1 DCS, SOS, PM, APC
				end = skipStringEscape(s, i+size, false)
			default:
				end = i + size
			}
			drop(i, end)
			i = end
			continue
		}
		i += size
	}
	if !modified {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func scanCSI(s string, start int) (end int, isSGR bool) {
	j := start
	sgrParams := true
	for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
		if !((s[j] >= '0' && s[j] <= '9') || s[j] == ';' || s[j] == ':') {
			sgrParams = false
		}
		j++
	}
	hasIntermediates := false
	for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
		hasIntermediates = true
		j++
	}
	if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
		finalByte := s[j]
		j++
		return j, sgrParams && !hasIntermediates && finalByte == 'm'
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
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == 0x9c || (r == utf8.RuneError && size == 1 && c == 0x9c) { // UTF-8 C1 ST (U+009C) or raw C1 ST
				return i + size
			}
			i += size
			continue
		}
		i++
	}
	return len(s)
}

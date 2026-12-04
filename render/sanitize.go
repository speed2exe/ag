package render

import (
	"strings"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"
)

// sanitizeTerminal strips ANSI/OSC/CSI/DCS escape sequences and dangerous C0/C1
// control characters from untrusted LLM/tool text while preserving newlines,
// tabs, and printable runes.
func sanitizeTerminal(s string) string {
	s = xansi.Strip(s)
	var b strings.Builder
	modified := false
	for i, r := range s {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if !modified {
				modified = true
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			continue
		}
		if modified {
			b.WriteRune(r)
		}
	}
	if modified {
		return b.String()
	}
	return s
}

// sanitizeRenderedANSI strips non-SGR escape sequences (OSC, DCS, APC, PM, SOS,
// non-SGR CSI, 2-byte/nF ESC sequences, bare ESC, and C1 escape sequences) and
// C0/C1 control characters (except '\n' and '\t') from rendered ANSI output,
// while preserving valid SGR CSI sequences (\x1b[[0-9;:]*m).
func sanitizeRenderedANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == '\x1b' {
			if i+1 >= len(s) {
				i++
				continue
			}
			switch s[i+1] {
			case '[':
				// CSI: preserve only valid SGR (\x1b[[0-9;:]*m).
				j := i + 2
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
					if sgrParams && !hasIntermediates && finalByte == 'm' {
						b.WriteString(s[i:j])
					}
				}
				i = j
			case ']':
				// OSC: terminated by BEL (\x07), ST (\x1b\\), C1 ST (\u009c), CAN/SUB, or ESC.
				i = skipStringEscape(s, i+2, true)
			case 'P', 'X', '^', '_':
				// DCS, SOS, PM, APC: terminated by ST (\x1b\\), C1 ST (\u009c), CAN/SUB, or ESC.
				i = skipStringEscape(s, i+2, false)
			default:
				// 2-byte / nF ESC sequence (intermediate 0x20..0x2f + final 0x30..0x7e) or bare ESC.
				j := i + 1
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
					j++
				}
				i = j
			}
			continue
		}
		if c < 0x20 {
			if c == '\n' || c == '\t' {
				b.WriteByte(c)
			}
			i++
			continue
		}
		if c == 0x7f {
			i++
			continue
		}
		if c < 0x80 {
			b.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			r = rune(c)
		}
		if r >= 0x80 && r <= 0x9f {
			switch r {
			case 0x9b: // C1 CSI
				j := i + size
				for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
					j++
				}
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
					j++
				}
				i = j
			case 0x9d: // C1 OSC
				i = skipStringEscape(s, i+size, true)
			case 0x90, 0x98, 0x9e, 0x9f: // C1 DCS, SOS, PM, APC
				i = skipStringEscape(s, i+size, false)
			default:
				i += size
			}
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func skipStringEscape(s string, i int, allowBEL bool) int {
	for i < len(s) {
		c := s[i]
		if allowBEL && c == '\x07' {
			return i + 1
		}
		if c == 0x18 || c == 0x1a { // CAN, SUB
			return i + 1
		}
		if c == '\x1b' {
			if i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
			return i
		}
		if c == 0xc2 && i+1 < len(s) && s[i+1] == 0x9c { // UTF-8 C1 ST (U+009C)
			return i + 2
		}
		i++
	}
	return len(s)
}

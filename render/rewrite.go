package render

import (
	"strings"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/speed2exe/ag/printer"
)

func (ep *EventPrinter) replaceOutput(rawText string, termWidth, leftOffset, initialCol int, rendered string, prefix ...string) {
	lines := countTextLines(rawText, termWidth, leftOffset, initialCol)
	args := make([]string, 0, len(prefix)+4)
	args = append(args, strings.Repeat(printer.ClearLine+printer.Up1Line, lines)+printer.ClearLine+"\r")
	args = append(args, prefix...)
	args = append(args, rendered, printer.Reset, "\n")
	ep.printer.Print(args...)
}

func countTextLines(text string, termWidth, leftOffset, initialCol int) int {
	lines := 0
	col := initialCol
	normalize := func() {
		if termWidth > 0 && col > termWidth {
			lines += (col - 1) / termWidth
			col = ((col - 1) % termWidth) + 1
		}
	}
	normalize()
	for state, rest := xansi.NormalState, text; len(rest) > 0; {
		seq, w, size, nextState := xansi.DecodeSequence(rest, state, nil)
		state = nextState
		rest = rest[max(size, 1):]
		switch seq {
		case "\n", "\r":
			if seq == "\n" {
				lines++
			}
			col = leftOffset
			normalize()
		case "\t":
			col = ((col / 8) + 1) * 8
			if termWidth > 0 {
				col = min(col, termWidth)
			}
		default:
			if w == 0 {
				continue
			}
			if termWidth > 0 && col+w > termWidth {
				lines++
				col = w
			} else {
				col += w
			}
		}
	}
	return lines
}

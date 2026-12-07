package render

import (
	"strings"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"github.com/speed2exe/ag/printer"
)

func (ep *EventPrinter) replaceOutput(rawText string, termWidth, leftOffset, initialCol int, rendered string, prefix ...string) {
	lines := countTextLines(rawText, termWidth, leftOffset, initialCol)
	args := make([]string, 0, len(prefix)+4)
	args = append(args, clearLines(lines))
	args = append(args, prefix...)
	args = append(args, rendered, printer.Reset, "\n")
	ep.printer.Print(args...)
}

func clearLines(count int) string {
	return strings.Repeat(printer.ClearLine+printer.Up1Line, count) + printer.ClearLine + "\r"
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
	for _, r := range xansi.Strip(text) {
		switch r {
		case '\n':
			lines++
			col = leftOffset
			normalize()
			continue
		case '\r':
			col = leftOffset
			normalize()
			continue
		case '\t':
			nextStop := ((col / 8) + 1) * 8
			if termWidth > 0 && nextStop > termWidth {
				col = termWidth
			} else {
				col = nextStop
			}
			continue
		}
		w := runewidth.RuneWidth(r)
		if termWidth > 0 && col+w > termWidth {
			lines++
			col = w
		} else {
			col += w
		}
	}
	return lines
}

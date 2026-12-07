package render

import (
	"slices"
	"strings"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/mattn/go-runewidth"
	"github.com/speed2exe/ag/printer"
)

func (ep *EventPrinter) replaceOutput(rawText string, termWidth, leftOffset, initialCol int, parts ...string) {
	lines := countTextLines(rawText, termWidth, leftOffset, initialCol)
	ep.printer.Print(slices.Concat([]string{clearLines(lines)}, parts, []string{"\n"})...)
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

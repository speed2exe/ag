package main

import (
	"slices"
	"sync"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/render"
)

// subagentObserver coordinates terminal rendering and indentation between the
// root agent (stack[0]) and any nested subagents running during a turn.
type subagentObserver struct {
	p     *printer.Printer
	mu    sync.Mutex
	stack []*render.EventPrinter
}

func newSubagentObserver(p *printer.Printer) *subagentObserver {
	return &subagentObserver{
		p:     p,
		stack: []*render.EventPrinter{render.NewEventPrinter(p)},
	}
}

func (o *subagentObserver) printEvent(ep *render.EventPrinter, ev models.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ep.Print(ev)
}

func (o *subagentObserver) finishLocked(ep *render.EventPrinter, ctxID string) {
	ep.FinishCurrentOutput()
	if ctxID != "" {
		o.p.Print(printer.ColorPurple, "--context-id ", ctxID, printer.Reset, "\n")
	}
}

func (o *subagentObserver) finishRoot(ctxID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.finishLocked(o.stack[0], ctxID)
}

func (o *subagentObserver) Observe() (func(models.Event), func(string)) {
	o.mu.Lock()
	o.stack[len(o.stack)-1].FinishCurrentOutput()
	o.p.Indent()
	ep := render.NewEventPrinter(o.p)
	o.stack = append(o.stack, ep)
	o.mu.Unlock()

	onEvent := func(ev models.Event) { o.printEvent(ep, ev) }
	onDone := func(ctxID string) {
		o.mu.Lock()
		defer o.mu.Unlock()
		idx := slices.Index(o.stack[1:], ep)
		if idx < 0 {
			return
		}
		o.stack = slices.Delete(o.stack, idx+1, idx+2)
		o.finishLocked(ep, ctxID)
		o.p.UnIndent()
	}
	return onEvent, onDone
}

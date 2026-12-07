package main

import (
	"slices"
	"sync"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/render"
)

// subagentObserver coordinates terminal rendering and indentation between the
// root agent and any nested subagents running during a turn.
type subagentObserver struct {
	p          *printer.Printer
	mu         sync.Mutex
	stack      []*render.EventPrinter
	nextTurn   uint64
	activeTurn uint64
}

func newSubagentObserver(p *printer.Printer) *subagentObserver {
	return &subagentObserver{
		p:     p,
		stack: []*render.EventPrinter{render.NewEventPrinter(p)},
	}
}

func (o *subagentObserver) resetSubagentsLocked() {
	if len(o.stack) <= 1 {
		return
	}
	for _, ep := range o.stack[1:] {
		ep.FinishCurrentOutput()
	}
	clear(o.stack[1:])
	o.stack = o.stack[:1]
	o.p.ResetIndent()
}

func (o *subagentObserver) beginTurn() func() {
	o.mu.Lock()
	o.resetSubagentsLocked()
	o.nextTurn++
	turnID := o.nextTurn
	o.activeTurn = turnID
	o.mu.Unlock()

	return func() {
		o.mu.Lock()
		if o.activeTurn == turnID {
			o.activeTurn = 0
			o.resetSubagentsLocked()
		}
		o.mu.Unlock()
	}
}

// printRoot serializes root-agent event rendering against concurrent subagent
// observation callbacks sharing the same terminal Printer.
func (o *subagentObserver) printRoot(ev models.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stack[0].Print(ev)
}

func (o *subagentObserver) finishRoot() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stack[0].FinishCurrentOutput()
}

func (o *subagentObserver) Observe() (func(models.Event), func(string)) {
	o.mu.Lock()
	turnID := o.activeTurn
	if turnID == 0 {
		o.mu.Unlock()
		return func(models.Event) {}, func(string) {}
	}
	parentEP := o.stack[len(o.stack)-1]
	parentEP.FinishCurrentOutput()
	o.p.Indent()
	ep := render.NewEventPrinter(o.p)
	o.stack = append(o.stack, ep)
	o.mu.Unlock()

	onEvent := func(ev models.Event) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.activeTurn != turnID {
			return
		}
		ep.Print(ev)
	}
	done := false
	onDone := func(ctxID string) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if done || o.activeTurn != turnID {
			return
		}
		done = true
		ep.FinishCurrentOutput()
		if ctxID != "" {
			o.p.Print(printer.ColorPurple, "--context-id ", ctxID, printer.Reset, "\n")
		}
		o.p.UnIndent()
		if idx := slices.Index(o.stack[1:], ep); idx >= 0 {
			o.stack = slices.Delete(o.stack, idx+1, idx+2)
		}
	}
	return onEvent, onDone
}

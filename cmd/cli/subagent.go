package main

import (
	"fmt"
	"slices"
	"sync"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/render"
)

type turnState struct {
	active bool
}

// subagentObserver coordinates terminal rendering and indentation between the
// root agent and any nested subagents running during a turn.
type subagentObserver struct {
	p       *printer.Printer
	rootEP  *render.EventPrinter
	mu      sync.Mutex
	stack   []*render.EventPrinter
	curTurn *turnState
}

func newSubagentObserver(p *printer.Printer, rootEP *render.EventPrinter) *subagentObserver {
	return &subagentObserver{
		p:      p,
		rootEP: rootEP,
		stack:  []*render.EventPrinter{rootEP},
	}
}

func (o *subagentObserver) beginTurn() func() {
	ts := &turnState{active: true}
	o.mu.Lock()
	if o.curTurn != nil {
		o.curTurn.active = false
	}
	if len(o.stack) > 1 {
		for _, ep := range o.stack[1:] {
			ep.FinishCurrentOutput()
		}
		o.stack = []*render.EventPrinter{o.rootEP}
		o.p.ResetIndent()
	}
	o.curTurn = ts
	o.mu.Unlock()

	return func() {
		o.mu.Lock()
		ts.active = false
		if o.curTurn == ts {
			o.curTurn = nil
			for _, ep := range o.stack[1:] {
				ep.FinishCurrentOutput()
			}
			o.stack = []*render.EventPrinter{o.rootEP}
			o.p.ResetIndent()
		}
		o.mu.Unlock()
	}
}

// printRoot serializes root-agent event rendering against concurrent subagent
// observation callbacks sharing the same terminal Printer.
func (o *subagentObserver) printRoot(ev models.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rootEP.Print(ev)
}

func (o *subagentObserver) finishRoot() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rootEP.FinishCurrentOutput()
}

func (o *subagentObserver) Observe() (func(models.Event), func(string)) {
	o.mu.Lock()
	ts := o.curTurn
	if ts == nil || !ts.active {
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
		if !ts.active {
			return
		}
		ep.Print(ev)
	}
	done := false
	onDone := func(ctxID string) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if done || !ts.active {
			return
		}
		done = true
		ep.FinishCurrentOutput()
		if ctxID != "" {
			o.p.Print(printer.ColorPurple, fmt.Sprintf("--context-id %s", ctxID), printer.Reset, "\n")
		}
		o.p.UnIndent()
		if idx := slices.Index(o.stack[1:], ep); idx >= 0 {
			o.stack = slices.Delete(o.stack, idx+1, idx+2)
		}
	}
	return onEvent, onDone
}

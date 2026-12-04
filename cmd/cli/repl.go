package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/readline"
)

type cliRunner struct {
	printer *printer.Printer
	subObs  *subagentObserver
	runtime *app.Runtime
	agent   *core.Agent
}

func (r *cliRunner) runInteractive(ctx context.Context) {
	settings := r.runtime.Settings
	ctxId := resolveInitialContextId(settings)

	// Restore interactive prompt history from SQLite.
	readline.StifleHistory(settings.HistoryMaxCount)
	if historyPrompts, err := r.runtime.Store.LoadHistory(settings.HistoryMaxCount); err != nil {
		log.Warnf("failed to load prompt history: %v", err)
	} else {
		for _, prompt := range historyPrompts {
			readline.AddHistory(prompt)
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		r.printer.Flush() // flush before blocking for user input to ensure all output is visible
		userPrompt, ok := getUserPrompt(ctx)
		if !ok || ctx.Err() != nil {
			return
		}
		if settings.HistoryMaxCount != 0 {
			readline.AddHistory(userPrompt)
		}
		if err := r.runtime.Store.AddHistory(userPrompt, settings.HistoryMaxCount); err != nil {
			log.Errorf("failed to save prompt history: %v", err)
		}

		nextCtxId, persisted := r.processPrompt(ctx, ctxId, userPrompt, settings.BellOnDone)
		if persisted {
			ctxId = nextCtxId
			persistSessionIfEnabled(settings, ctxId)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func (r *cliRunner) processPrompt(
	ctx context.Context,
	contextId string,
	userPrompt string,
	notifyWhenUnfocused bool,
) (string, bool) {
	// Cancel only the active turn on Ctrl+C without exiting the REPL.
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()

	var focus *focusTracker
	if notifyWhenUnfocused {
		focus = startFocusTracker(r.printer)
		defer focus.Stop()
	}

	endTurn := r.subObs.beginTurn()
	defer endTurn()
	nextCtxId, eventStream := r.agent.Run(ctx, contextId, userPrompt)
	for ev := range eventStream {
		r.subObs.printRoot(ev)
	}
	endTurn()
	r.subObs.finishRoot()

	persisted := true
	if r.runtime.Store != nil {
		exists, err := r.runtime.Store.HasContext(nextCtxId)
		if err != nil {
			log.Warnf("failed to check whether context %s was persisted: %v", nextCtxId, err)
			persisted = false
		} else if !exists {
			persisted = false
		}
	}
	if persisted {
		r.printer.Print(printer.ColorPurple, fmt.Sprintf("--context-id %s", nextCtxId), printer.Reset, "\n")
	}
	if !focus.Stop() && ctx.Err() == nil {
		r.printer.Print(printer.Bell)
		r.printer.Flush()
	}
	return nextCtxId, persisted
}

func getUserPrompt(ctx context.Context) (string, bool) {
	var sb strings.Builder
	for {
		if ctx.Err() != nil {
			return "", false
		}
		line, err := readline.ReadLine("> ")
		if err != nil {
			if errors.Is(err, readline.ErrInterrupt) {
				sb.Reset()
				continue
			}
			if !errors.Is(err, io.EOF) {
				log.Errorf("readline error: %v", err)
			}
			return "", false
		}
		if line == "" {
			if sb.Len() > 0 {
				return sb.String(), true
			}
			continue
		}
		if before, ok := strings.CutSuffix(line, "\\"); ok { // line continuation with trailing backslash
			sb.WriteString(before)
			sb.WriteByte('\n')
			continue
		}
		sb.WriteString(line)
		return sb.String(), true
	}
}

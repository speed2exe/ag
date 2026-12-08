package main

import (
	"context"
	"errors"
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
	subObs  *subagentObserver
	runtime *app.Runtime
	agent   *core.Agent
	ctxId   string
}

func (r *cliRunner) runInteractive(ctx context.Context) {
	settings := r.runtime.Settings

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

		r.processPrompt(ctx, userPrompt, settings.BellOnDone)
	}
}

func (r *cliRunner) processPrompt(ctx context.Context, userPrompt string, bellOnDone bool) {
	// Cancel only the active turn on Ctrl+C without exiting the REPL.
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()

	eventStream, getCtxId := r.agent.Run(ctx, r.ctxId, userPrompt)
	for ev := range eventStream {
		r.subObs.printRoot(ev)
	}
	nextCtxId := getCtxId()
	r.subObs.finishRoot(nextCtxId)
	if ctx.Err() == nil && bellOnDone {
		r.subObs.p.Print(printer.Bell)
	}
	if nextCtxId != "" {
		r.ctxId = nextCtxId
		if s := r.runtime.Settings; s.SessionKey != "" {
			if err := saveSession(s.SessionPath, s.SessionKey, nextCtxId); err != nil {
				log.Errorf("failed to save session file %s: %v", s.SessionPath, err)
			}
		}
	}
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
		if line == "" && sb.Len() == 0 {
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

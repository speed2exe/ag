// Command cli runs the interactive or piped ag coding agent CLI.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/readline"
	"github.com/speed2exe/ag/setting"
	"golang.org/x/term"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	p := printer.New(os.Stdout)
	if err := mainErr(ctx, p); err != nil {
		p.Print(printer.ColorRed, err.Error(), printer.Reset, "\n")
		os.Exit(1)
	}
}

func mainErr(ctx context.Context, p *printer.Printer) error {
	settings, err := setting.Init()
	if err != nil {
		return fmt.Errorf("failed to parse arguments: %w.\nUse -h/--help for usage", err)
	}

	rt, err := app.Init(ctx, settings, app.Options{Log: p.Log})
	if err != nil {
		return err
	}
	defer rt.Close()

	subObs := newSubagentObserver(p)
	agent := rt.NewAgent(app.AgentOptions{SubagentObserver: subObs.Observe})
	ctxId := resolveInitialContextId(settings)

	processPrompt := func(userPrompt string, bellOnDone bool) {
		// Cancel only the active turn on Ctrl+C without exiting the REPL.
		turnCtx, cancel := signal.NotifyContext(ctx, os.Interrupt)
		defer cancel()

		eventStream, getCtxId := agent.Run(turnCtx, ctxId, userPrompt)
		for ev := range eventStream {
			subObs.printEvent(subObs.stack[0], ev)
		}
		nextCtxId := getCtxId()
		subObs.finishRoot(nextCtxId)
		if turnCtx.Err() == nil && bellOnDone {
			p.Print(printer.Bell)
		}
		if nextCtxId != "" {
			ctxId = nextCtxId
			if settings.SessionKey != "" {
				if err := saveSession(settings.SessionPath, settings.SessionKey, nextCtxId); err != nil {
					log.Errorf("failed to save session file %s: %v", settings.SessionPath, err)
				}
			}
		}
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("error reading user input from stdin: %w", err)
		}
		processPrompt(string(input), false)
		return nil
	}

	// Restore interactive prompt history from SQLite.
	readline.StifleHistory(settings.HistoryMaxCount)
	if historyPrompts, err := rt.Store.LoadHistory(settings.HistoryMaxCount); err != nil {
		log.Warnf("failed to load prompt history: %v", err)
	} else {
		for _, prompt := range historyPrompts {
			readline.AddHistory(prompt)
		}
	}

	for {
		userPrompt, ok := getUserPrompt(ctx)
		if !ok || ctx.Err() != nil {
			return nil
		}
		if settings.HistoryMaxCount != 0 {
			readline.AddHistory(userPrompt)
		}
		if err := rt.Store.AddHistory(userPrompt, settings.HistoryMaxCount); err != nil {
			log.Errorf("failed to save prompt history: %v", err)
		}
		processPrompt(userPrompt, settings.BellOnDone)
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

// Command cli runs the interactive or piped ag coding agent CLI.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/readline"
	"github.com/speed2exe/ag/render"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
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
	settings, err := setting.Init(false)
	if err != nil {
		return err
	}

	rt, err := app.Init(ctx, settings, p.Log)
	if err != nil {
		return err
	}
	defer rt.Close()

	subObs := newSubagentObserver(p)
	agent := rt.NewAgent(app.AgentOptions{SubagentObserver: subObs.observe})
	ctxId := resolveInitialContextId(rt.Store, settings)

	processPrompt := func(userPrompt string, bellOnDone bool) {
		// Cancel only the active turn on Ctrl+C without exiting the REPL.
		turnCtx, cancel := signal.NotifyContext(ctx, os.Interrupt)
		defer cancel()

		nextCtxId := agent.Run(turnCtx, ctxId, userPrompt, subObs.active.Print)
		subObs.active.FinishCurrentOutput()
		if turnCtx.Err() != nil && ctx.Err() == nil && p.IsTTY() {
			p.Print("^C\n")
		}
		subObs.finish(nextCtxId)
		if turnCtx.Err() == nil && bellOnDone {
			p.Print(printer.Bell)
		}
		if nextCtxId != "" {
			ctxId = nextCtxId
			if settings.SessionKey != "" {
				if err := rt.Store.SaveSession(settings.SessionKey, nextCtxId); err != nil {
					slog.Error("failed to save session", "key", settings.SessionKey, "err", err)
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
		slog.Warn("failed to load prompt history", "err", err)
	} else {
		for _, prompt := range historyPrompts {
			readline.AddHistory(prompt)
		}
	}

	for ctx.Err() == nil {
		userPrompt, ok := getUserPrompt()
		if !ok || ctx.Err() != nil {
			break
		}
		if settings.HistoryMaxCount != 0 {
			readline.AddHistory(userPrompt)
			if err := rt.Store.AddHistory(userPrompt, settings.HistoryMaxCount); err != nil {
				slog.Error("failed to save prompt history", "err", err)
			}
		}
		processPrompt(userPrompt, settings.BellOnDone)
	}
	return nil
}

func getUserPrompt() (string, bool) {
	var sb strings.Builder
	for {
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

func resolveInitialContextId(st *store.Store, settings *setting.Settings) string {
	if settings.SessionKey == "" {
		return settings.ContextId
	}
	sessCtxId, err := st.GetSession(settings.SessionKey)
	if err != nil {
		slog.Warn("failed to load session", "key", settings.SessionKey, "err", err)
	}
	return cmp.Or(sessCtxId, settings.ContextId)
}

// subagentObserver coordinates terminal rendering and indentation between the
// root agent and any nested subagents running during a turn.
type subagentObserver struct {
	p      *printer.Printer
	active *render.EventPrinter
}

func newSubagentObserver(p *printer.Printer) *subagentObserver {
	return &subagentObserver{p: p, active: render.NewEventPrinter(p)}
}

func (o *subagentObserver) finish(ctxID string) {
	o.active.FinishCurrentOutput()
	if ctxID != "" {
		o.p.Print(printer.ColorPurple, "--context-id ", ctxID, printer.Reset, "\n")
	}
}

func (o *subagentObserver) observe() (func(models.Event), func(string)) {
	prev := o.active
	prev.FinishCurrentOutput()
	o.p.Indent()
	ep := render.NewEventPrinter(o.p)
	o.active = ep

	var once sync.Once
	return ep.Print, func(ctxID string) {
		once.Do(func() {
			o.finish(ctxID)
			o.p.UnIndent()
			o.active = prev
		})
	}
}

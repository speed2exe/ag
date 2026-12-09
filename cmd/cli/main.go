// Command cli runs the interactive or piped ag coding agent CLI.
package main

import (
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
	settings, err := setting.Init()
	if err != nil {
		return err
	}

	rt, err := app.Init(ctx, settings, p.Log)
	if err != nil {
		return err
	}
	defer rt.Close()

	subObs := newSubagentObserver(p)
	agent := rt.NewAgent(app.AgentOptions{SubagentObserver: subObs.Observe})
	ctxId := resolveInitialContextId(rt.Store, settings)

	processPrompt := func(userPrompt string, bellOnDone bool) {
		// Cancel only the active turn on Ctrl+C without exiting the REPL.
		turnCtx, cancel := signal.NotifyContext(ctx, os.Interrupt)
		defer cancel()

		eventStream, getCtxId := agent.Run(turnCtx, ctxId, userPrompt)
		for ev := range eventStream {
			subObs.printRoot(ev)
		}
		nextCtxId := getCtxId()
		subObs.finishRoot(nextCtxId)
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

	for {
		userPrompt, ok := getUserPrompt(ctx)
		if !ok || ctx.Err() != nil {
			return nil
		}
		if settings.HistoryMaxCount != 0 {
			readline.AddHistory(userPrompt)
		}
		if err := rt.Store.AddHistory(userPrompt, settings.HistoryMaxCount); err != nil {
			slog.Error("failed to save prompt history", "err", err)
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

func resolveInitialContextId(st *store.Store, settings *setting.Settings) string {
	if settings.SessionKey == "" {
		return settings.ContextId
	}
	sessCtxId, err := st.GetSession(settings.SessionKey)
	if err != nil {
		slog.Warn("failed to load session", "key", settings.SessionKey, "err", err)
		return settings.ContextId
	}
	if sessCtxId != "" {
		return sessCtxId
	}
	return settings.ContextId
}

// subagentObserver coordinates terminal rendering and indentation between the
// root agent and any nested subagents running during a turn.
type subagentObserver struct {
	p      *printer.Printer
	mu     sync.Mutex
	root   *render.EventPrinter
	active *render.EventPrinter
}

func newSubagentObserver(p *printer.Printer) *subagentObserver {
	root := render.NewEventPrinter(p)
	return &subagentObserver{p: p, root: root, active: root}
}

func (o *subagentObserver) printRoot(ev models.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.root.Print(ev)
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
	o.finishLocked(o.root, ctxID)
}

func (o *subagentObserver) Observe() (func(models.Event), func(string)) {
	o.mu.Lock()
	prev := o.active
	prev.FinishCurrentOutput()
	o.p.Indent()
	ep := render.NewEventPrinter(o.p)
	o.active = ep
	o.mu.Unlock()

	var done bool
	onEvent := func(ev models.Event) {
		o.mu.Lock()
		defer o.mu.Unlock()
		ep.Print(ev)
	}
	onDone := func(ctxID string) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if done {
			return
		}
		done = true
		o.finishLocked(ep, ctxID)
		o.p.UnIndent()
		o.active = prev
	}
	return onEvent, onDone
}

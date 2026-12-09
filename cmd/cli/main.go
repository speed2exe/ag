// Command cli runs the interactive or piped ag coding agent CLI.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/internal/fileutil"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/readline"
	"github.com/speed2exe/ag/render"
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
		return err
	}

	rt, err := app.Init(ctx, settings, p.Log)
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

func resolveInitialContextId(settings *setting.Settings) string {
	if settings.SessionKey == "" {
		return settings.ContextId
	}
	sessions, err := fileutil.LoadStringMap(settings.SessionPath)
	if err != nil {
		log.Warnf("failed to load session file %s: %v", settings.SessionPath, err)
		return settings.ContextId
	}
	if sessCtxId, exists := sessions[settings.SessionKey]; exists {
		return sessCtxId
	}
	if len(sessions) > 0 {
		log.Warnf("session key %s not found in session file %s", settings.SessionKey, settings.SessionPath)
	}
	return settings.ContextId
}

func saveSession(path, key, ctxId string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("session file path must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}
	unlock, err := lockSessionFile(path)
	if err != nil {
		return fmt.Errorf("lock session file: %w", err)
	}
	defer unlock()

	sessions, err := fileutil.LoadStringMap(path)
	if err != nil {
		return fmt.Errorf("load existing sessions: %w", err)
	}
	sessions[key] = ctxId
	return fileutil.SaveStringMap(path, sessions)
}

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

func (o *subagentObserver) printRoot(ev models.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stack[0].Print(ev)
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

	onEvent := func(ev models.Event) {
		o.mu.Lock()
		defer o.mu.Unlock()
		ep.Print(ev)
	}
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

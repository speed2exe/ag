// Command cli runs the interactive or piped ag coding agent CLI.
package main

import (
	"context"
	"encoding/json/v2"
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
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/internal/fileutil"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/readline"
	"github.com/speed2exe/ag/render"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	p := printer.New(os.Stdout)
	defer p.Flush()
	if err := mainErr(ctx, p); err != nil {
		p.Print(printer.ColorRed, err.Error(), "\n", printer.Reset)
		p.Flush()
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

	eventPrinter := render.NewEventPrinter(p)
	subObs := newSubagentObserver(p, eventPrinter)
	agent := rt.NewAgent(app.AgentOptions{
		SubagentObserver: subObs.Observe,
	})
	if setting.StdinIsTerm {
		runInteractive(ctx, p, eventPrinter, subObs, rt, agent)
	} else {
		ctxId := resolveInitialContextId(settings)
		nextCtxId, persisted := processPrompt(ctx, p, eventPrinter, subObs, rt.Store, agent, ctxId, settings.UserInput, false)
		if persisted {
			persistSessionIfEnabled(settings, nextCtxId)
		}
	}
	return nil
}

type turnState struct {
	active bool
}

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
	for _, ep := range o.stack[1:] {
		ep.FinishCurrentOutput()
	}
	o.curTurn = ts
	o.stack = []*render.EventPrinter{o.rootEP}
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
	onDone := func(ctxID string) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if !ts.active {
			return
		}
		ep.FinishCurrentOutput()
		if ctxID != "" {
			o.p.Print(printer.ColorPurple, fmt.Sprintf("--context-id %s\n", ctxID), printer.Reset)
		}
		o.p.UnIndent()
		if idx := slices.Index(o.stack[1:], ep); idx >= 0 {
			o.stack = slices.Delete(o.stack, idx+1, idx+2)
		}
	}
	return onEvent, onDone
}

func resolveInitialContextId(settings *setting.Settings) string {
	ctxId := settings.ContextId
	if settings.SessionKey != "" {
		if sessions, err := loadSessions(settings.SessionPath); err != nil {
			log.Warnf("failed to load session file %s: %v", settings.SessionPath, err)
		} else if sessCtxId, exists := sessions[settings.SessionKey]; exists {
			ctxId = sessCtxId
		} else if len(sessions) > 0 {
			log.Warnf("session key %s not found in session file %s", settings.SessionKey, settings.SessionPath)
		}
	}
	return ctxId
}

func persistSessionIfEnabled(settings *setting.Settings, ctxId string) {
	if settings.SessionKey == "" || ctxId == "" {
		return
	}
	if err := saveSession(settings.SessionPath, settings.SessionKey, ctxId); err != nil {
		log.Errorf("failed to save session file %s: %v", settings.SessionPath, err)
	}
}

func runInteractive(ctx context.Context, p *printer.Printer, eventPrinter *render.EventPrinter, subObs *subagentObserver, rt *app.Runtime, agent *core.Agent) {
	settings := rt.Settings
	ctxId := resolveInitialContextId(settings)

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
		if ctx.Err() != nil {
			return
		}
		p.Flush() // flush before blocking for user input to ensure all output is visible
		userPrompt, ok := getUserPrompt(ctx)
		if !ok || ctx.Err() != nil {
			return
		}
		if settings.HistoryMaxCount != 0 {
			readline.AddHistory(userPrompt)
		}
		if err := rt.Store.AddHistory(userPrompt, settings.HistoryMaxCount); err != nil {
			log.Errorf("failed to save prompt history: %v", err)
		}

		nextCtxId, persisted := processPrompt(ctx, p, eventPrinter, subObs, rt.Store, agent, ctxId, userPrompt, settings.BellOnDone)
		if persisted {
			ctxId = nextCtxId
			persistSessionIfEnabled(settings, ctxId)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func loadSessions(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return map[string]string{}, nil
	}
	sessions := map[string]string{}
	if err := json.Unmarshal(data, &sessions); err != nil {
		return nil, err
	}
	if sessions == nil {
		sessions = map[string]string{}
	}
	return sessions, nil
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

	sessions, err := loadSessions(path)
	if err != nil {
		return fmt.Errorf("load existing sessions: %w", err)
	}
	sessions[key] = ctxId
	data, err := json.Marshal(sessions, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	return fileutil.WriteAtomic(path, data)
}

func processPrompt(
	ctx context.Context,
	p *printer.Printer,
	eventPrinter *render.EventPrinter,
	subObs *subagentObserver,
	st *store.Store,
	agent *core.Agent,
	contextId string,
	userPrompt string,
	notifyWhenUnfocused bool,
) (string, bool) {
	// Cancel only the active turn on Ctrl+C without exiting the REPL.
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()

	var focus *focusTracker
	if notifyWhenUnfocused {
		focus = startFocusTracker(p)
		defer focus.Stop()
	}

	endTurn := subObs.beginTurn()
	nextCtxId, eventStream := agent.Run(ctx, contextId, userPrompt)
	for ev := range eventStream {
		eventPrinter.Print(ev)
	}
	endTurn()
	eventPrinter.FinishCurrentOutput()

	persisted := true
	if st != nil {
		exists, err := st.HasContext(nextCtxId)
		if err != nil {
			log.Warnf("failed to check whether context %s was persisted: %v", nextCtxId, err)
			persisted = false
		} else if !exists {
			persisted = false
		}
	}
	if persisted {
		p.Print(printer.ColorPurple, fmt.Sprintf("--context-id %s\n", nextCtxId), printer.Reset)
	}
	if !focus.Stop() && ctx.Err() == nil {
		p.Print(printer.Bell)
		p.Flush()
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

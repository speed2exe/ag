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
	agent := rt.NewAgent(app.AgentOptions{
		SubagentObserver: newSubagentObserver(p, eventPrinter),
	})
	if setting.StdinIsTerm {
		runInteractive(ctx, p, eventPrinter, rt, agent)
	} else {
		processPrompt(ctx, p, eventPrinter, agent, settings.ContextId, settings.UserInput, false)
	}
	return nil
}

func newSubagentObserver(p *printer.Printer, rootEP *render.EventPrinter) func() (func(models.Event), func(string)) {
	var mu sync.Mutex
	stack := []*render.EventPrinter{rootEP}
	return func() (func(models.Event), func(string)) {
		mu.Lock()
		parentEP := stack[len(stack)-1]
		parentEP.FinishCurrentOutput()
		p.Indent()
		ep := render.NewEventPrinter(p)
		stack = append(stack, ep)
		mu.Unlock()

		return ep.Print, func(ctxID string) {
			mu.Lock()
			ep.FinishCurrentOutput()
			p.Print(printer.ColorPurple, fmt.Sprintf("--context-id %s\n", ctxID), printer.Reset)
			p.UnIndent()
			if len(stack) > 1 && stack[len(stack)-1] == ep {
				stack = stack[:len(stack)-1]
			}
			mu.Unlock()
		}
	}
}

func runInteractive(ctx context.Context, p *printer.Printer, eventPrinter *render.EventPrinter, rt *app.Runtime, agent *core.Agent) {
	settings := rt.Settings
	ctxId := settings.ContextId

	// Restore session-key -> context-ID mapping when enabled.
	if settings.SessionKey != "" {
		if sessions, err := loadSessions(settings.SessionPath); err != nil {
			log.Warnf("failed to load session file %s: %v", settings.SessionPath, err)
		} else if sessCtxId, exists := sessions[settings.SessionKey]; exists {
			ctxId = sessCtxId
		} else if len(sessions) > 0 {
			log.Warnf("session key %s not found in session file %s", settings.SessionKey, settings.SessionPath)
		}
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
		if ctx.Err() != nil {
			return
		}
		p.Flush() // flush before blocking for user input to ensure all output is visible
		userPrompt, ok := getUserPrompt(ctx)
		if !ok || ctx.Err() != nil {
			return
		}
		readline.AddHistory(userPrompt)
		if err := rt.Store.AddHistory(userPrompt, settings.HistoryMaxCount); err != nil {
			log.Errorf("failed to save prompt history: %v", err)
		}

		ctxId = processPrompt(ctx, p, eventPrinter, agent, ctxId, userPrompt, settings.BellOnDone)
		if settings.SessionKey != "" && ctxId != "" {
			if err := saveSession(settings.SessionPath, settings.SessionKey, ctxId); err != nil {
				log.Errorf("failed to save session file %s: %v", settings.SessionPath, err)
			}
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
	sessions, err := loadSessions(path)
	if err != nil {
		return fmt.Errorf("load existing sessions: %w", err)
	}
	sessions[key] = ctxId
	data, err := json.Marshal(sessions)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}
	return fileutil.WriteAtomic(path, data)
}

func processPrompt(
	ctx context.Context,
	p *printer.Printer,
	eventPrinter *render.EventPrinter,
	agent *core.Agent,
	contextId string,
	userPrompt string,
	notifyWhenUnfocused bool,
) string {
	// Cancel only the active turn on Ctrl+C without exiting the REPL.
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt)
	defer cancel()

	var focus *focusTracker
	if notifyWhenUnfocused {
		focus = startFocusTracker(p)
		defer focus.Stop()
	}

	nextCtxId, eventStream := agent.Run(ctx, contextId, userPrompt)
	for ev := range eventStream {
		eventPrinter.Print(ev)
	}
	eventPrinter.FinishCurrentOutput()
	p.Print(printer.ColorPurple, fmt.Sprintf("--context-id %s\n", nextCtxId), printer.Reset)
	if !focus.Stop() && ctx.Err() == nil {
		p.Print(printer.Bell)
		p.Flush()
	}
	return nextCtxId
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

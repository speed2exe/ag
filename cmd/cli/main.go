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

	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/readline"
	"github.com/speed2exe/ag/render"
	"github.com/speed2exe/ag/setting"
)

func main() {
	ctx := context.Background()
	p := printer.New(ctx, os.Stdout)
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

	rt, ctx, err := app.Init(ctx, p, settings)
	if err != nil {
		return err
	}
	defer rt.Close()

	eventPrinter := render.NewEventPrinter(p)
	if setting.StdinIsTerm {
		runInteractive(ctx, p, eventPrinter, rt)
	} else {
		processPrompt(ctx, p, eventPrinter, rt, settings.ContextId, settings.UserInput, false)
	}
	return nil
}

func runInteractive(ctx context.Context, p *printer.Printer, eventPrinter *render.EventPrinter, rt *app.Runtime) {
	settings := rt.Settings
	ctxId := settings.ContextId

	// Restore session-key -> context-ID mapping when enabled.
	if settings.SessionKey != "" {
		ctxIdBySessionKey := map[string]string{}
		if loadJSONFile(settings.SessionPath, "session key", &ctxIdBySessionKey) {
			if sessCtxId, exists := ctxIdBySessionKey[settings.SessionKey]; exists {
				ctxId = sessCtxId
			} else {
				log.Warnf("session key %s not found in session file %s", settings.SessionKey, settings.SessionPath)
			}
		}
	}

	// Restore and persist interactive prompt history.
	var historyPrompts []string
	if loadJSONFile(settings.HistoryFilePath, "history", &historyPrompts) {
		for _, prompt := range historyPrompts {
			readline.AddHistory(prompt)
		}
	}
	defer func() {
		if settings.HistoryMaxCount >= 0 && len(historyPrompts) > settings.HistoryMaxCount {
			historyPrompts = historyPrompts[len(historyPrompts)-settings.HistoryMaxCount:]
		}
		saveJSONFile(settings.HistoryFilePath, "history", historyPrompts)
	}()

	for {
		p.Flush() // flush before blocking for user input to ensure all output is visible
		userPrompt, err := getUserPrompt()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				p.Print(printer.ColorRed, err.Error(), "\n", printer.Reset)
			}
			return
		}
		historyPrompts = append(historyPrompts, userPrompt)
		readline.AddHistory(userPrompt)

		ctxId = processPrompt(ctx, p, eventPrinter, rt, ctxId, userPrompt, settings.BellOnDone)
		if settings.SessionKey != "" && ctxId != "" {
			latest := map[string]string{}
			loadJSONFile(settings.SessionPath, "session key", &latest)
			latest[settings.SessionKey] = ctxId
			saveJSONFile(settings.SessionPath, "session key", latest)
		}
	}
}

func loadJSONFile(path, label string, dst any) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warnf("failed to read %s file %s: %v", label, path, err)
		}
		return false
	}
	if err := json.Unmarshal(data, dst); err != nil {
		log.Errorf("failed to unmarshal %s file %s: %v", label, path, err)
		return false
	}
	return true
}

func saveJSONFile(path, label string, src any) {
	if err := writeJSONFileAtomic(path, src); err != nil {
		log.Errorf("failed to save %s file %s: %v", label, path, err)
	}
}

func writeJSONFileAtomic(path string, src any) (retErr error) {
	data, err := json.Marshal(src)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if retErr != nil {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func processPrompt(
	ctx context.Context,
	p *printer.Printer,
	eventPrinter *render.EventPrinter,
	rt *app.Runtime,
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

	nextCtxId, eventStream := core.GenerateStream(ctx, rt.Model, rt.Tools, rt.Instructions, contextId, userPrompt)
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

func getUserPrompt() (string, error) {
	var sb strings.Builder
	for {
		line, err := readline.ReadLine("> ")
		if err != nil {
			return "", fmt.Errorf("readline error: %w", err)
		}
		if line == "" {
			if sb.Len() > 0 {
				return sb.String(), nil
			}
			continue
		}
		if before, ok := strings.CutSuffix(line, "\\"); ok { // line continuation with trailing backslash
			sb.WriteString(before)
			sb.WriteByte('\n')
			continue
		}
		sb.WriteString(line)
		return sb.String(), nil
	}
}

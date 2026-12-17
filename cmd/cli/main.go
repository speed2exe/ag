// Command cli runs the interactive or piped ag coding agent CLI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/readline"
	"github.com/speed2exe/ag/render"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
	"golang.org/x/term"
)

func main() {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	p := render.NewPrinter(os.Stdout)
	if err := mainErr(ctx, p); err != nil {
		render.NewPrinter(os.Stderr).Error(err.Error())
		os.Exit(1)
	}
}

func mainErr(ctx context.Context, p *render.Printer) error {
	settings, err := setting.InitCLI()
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	initCtx, stopInit := signal.NotifyContext(ctx, os.Interrupt)
	rt, err := app.Init(initCtx, settings, p.Log)
	stopInit()
	if err != nil {
		return err
	}
	defer rt.Close()

	ep := render.NewEventPrinter(p)
	agent := rt.NewAgent(app.AgentOptions{SubagentObserver: ep.SubagentObserver()})
	cli := settings.CLI
	ctxId := resolveInitialContextID(rt.Store, cli)

	processPrompt := func(userPrompt string, bellOnDone bool) error {
		// Cancel only the active turn on Ctrl+C without exiting the REPL.
		turnCtx, cancel := signal.NotifyContext(ctx, os.Interrupt)
		defer cancel()

		nextCtxId := agent.Run(turnCtx, ctxId, userPrompt, ep.Print)
		ep.FinishCurrentOutput()
		if turnCtx.Err() != nil && ctx.Err() == nil && p.IsTTY() {
			p.Print("^C\n")
		}
		p.ContextID(nextCtxId)
		if turnCtx.Err() == nil && bellOnDone {
			p.Bell()
		}
		if nextCtxId != "" {
			ctxId = nextCtxId
			if cli.SessionKey != "" {
				if err := rt.Store.SaveSession(cli.SessionKey, nextCtxId); err != nil {
					slog.Error("failed to save session", "key", cli.SessionKey, "err", err)
				}
			}
		}
		return turnCtx.Err()
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("error reading user input from stdin: %w", err)
		}
		return processPrompt(string(input), false)
	}

	// Restore interactive prompt history from SQLite.
	readline.StifleHistory(cli.HistoryMaxCount)
	if historyPrompts, err := rt.Store.LoadHistory(cli.HistoryMaxCount); err != nil {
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
		if cli.HistoryMaxCount != 0 {
			readline.AddHistory(userPrompt)
			if err := rt.Store.AddHistory(userPrompt, cli.HistoryMaxCount); err != nil {
				slog.Error("failed to save prompt history", "err", err)
			}
		}
		_ = processPrompt(userPrompt, cli.BellOnDone)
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

func resolveInitialContextID(st *store.Store, cli setting.CLISettings) string {
	if cli.SessionKey == "" {
		return cli.ContextID
	}
	sessCtxId, err := st.GetSession(cli.SessionKey)
	if err != nil {
		slog.Warn("failed to load session", "key", cli.SessionKey, "err", err)
	}
	return sessCtxId
}

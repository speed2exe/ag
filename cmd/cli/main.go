// Command cli runs the interactive or piped ag coding agent CLI.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/render"
	"github.com/speed2exe/ag/setting"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	p := printer.New(os.Stdout)
	defer p.Close()
	if err := mainErr(ctx, p); err != nil {
		p.Print(printer.ColorRed, err.Error(), printer.Reset, "\n")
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
	runner := &cliRunner{
		printer: p,
		subObs:  subObs,
		runtime: rt,
		agent:   agent,
	}
	if setting.StdinIsTerm {
		runner.runInteractive(ctx)
	} else {
		ctxId := resolveInitialContextId(settings)
		nextCtxId, persisted := runner.processPrompt(ctx, ctxId, settings.UserInput, false)
		if persisted {
			persistSessionIfEnabled(settings, nextCtxId)
		}
	}
	return nil
}

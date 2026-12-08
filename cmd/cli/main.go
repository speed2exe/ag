// Command cli runs the interactive or piped ag coding agent CLI.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/printer"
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
	agent := rt.NewAgent(app.AgentOptions{
		SubagentObserver: subObs.Observe,
	})
	runner := &cliRunner{
		printer: p,
		subObs:  subObs,
		runtime: rt,
		agent:   agent,
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		runner.runInteractive(ctx)
	} else {
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fmt.Errorf("error reading user input from stdin: %w", err)
		}
		ctxId := resolveInitialContextId(settings)
		persistSessionIfEnabled(settings, runner.processPrompt(ctx, ctxId, string(input), false))
	}
	return nil
}

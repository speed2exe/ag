// Command a2a runs ag as an A2A (Agent2Agent) protocol server.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/speed2exe/ag/a2aserver"
	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/setting"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	p := printer.New(os.Stderr)
	if err := mainErr(ctx, p); err != nil {
		p.Print(printer.ColorRed, err.Error(), printer.Reset, "\n")
		os.Exit(1)
	}
}

func mainErr(ctx context.Context, p *printer.Printer) error {
	settings, err := setting.InitA2AServer()
	if err != nil {
		return err
	}

	rt, err := app.Init(ctx, settings, p.Log)
	if err != nil {
		return err
	}
	defer rt.Close()

	srv, err := a2aserver.New(rt)
	if err != nil {
		return fmt.Errorf("failed to initialize A2A server: %w", err)
	}
	defer srv.Close()

	srv.LogStartup(p.Log)
	if err := srv.Serve(ctx); err != nil {
		return fmt.Errorf("A2A server exited with error: %w", err)
	}
	p.Log("A2A server shut down gracefully\n")
	return nil
}

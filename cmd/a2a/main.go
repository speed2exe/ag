// Command a2a runs ag as an A2A (Agent2Agent) protocol server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/speed2exe/ag/a2aserver"
	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/setting"
)

func main() {
	slog.SetDefault(slog.New(slog.DiscardHandler))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := mainErr(ctx); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func mainErr(ctx context.Context) error {
	settings, err := setting.InitA2AServer()
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	logStderr := func(s string) { _, _ = fmt.Fprint(os.Stderr, s) }
	rt, err := app.Init(ctx, settings, logStderr)
	if err != nil {
		return err
	}
	defer rt.Close()

	srv, err := a2aserver.New(rt, logStderr)
	if err != nil {
		return fmt.Errorf("failed to initialize A2A server: %w", err)
	}
	defer srv.Close()

	if err := srv.Serve(ctx); err != nil {
		return fmt.Errorf("A2A server exited with error: %w", err)
	}
	logStderr("A2A server shut down gracefully\n")
	return nil
}

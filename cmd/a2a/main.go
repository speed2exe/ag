// Command a2a runs ag as an A2A (Agent2Agent) protocol server.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/a2aserver"
	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/setting"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	p := printer.New(os.Stderr)
	defer p.Close()
	if err := mainErr(ctx, p); err != nil {
		p.Print(printer.ColorRed, err.Error(), printer.Reset, "\n")
		p.Flush()
		os.Exit(1)
	}
}

func mainErr(ctx context.Context, p *printer.Printer) error {
	settings, err := setting.InitA2AServer()
	if err != nil {
		return fmt.Errorf("failed to parse arguments: %w.\nUse -h/--help for usage", err)
	}

	rt, err := app.Init(ctx, settings, app.Options{Log: p.Log})
	if err != nil {
		return err
	}
	defer rt.Close()

	srv, err := a2aserver.New(rt)
	if err != nil {
		return fmt.Errorf("failed to initialize A2A server: %w", err)
	}
	defer srv.Close()

	card := srv.PublicCard()
	baseURL := srv.HTTPBaseURL()
	logf := func(format string, args ...any) {
		p.Log(fmt.Sprintf(format, args...))
	}
	logf("A2A server %q listening on %s\n", card.Name, srv.HTTPAddr())
	logf("  Agent Card: %s%s\n", baseURL, a2asrv.WellKnownAgentCardPath)
	logf("  JSON-RPC:   %s%s\n", baseURL, a2aserver.PathJSONRPC)
	logf("  HTTP+JSON:  %s\n", baseURL)
	if settings.A2aServerCompatV0 {
		logf("  v0.3 Card:  %s%s\n", baseURL, a2aserver.PathLegacyAgentCard)
		logf("  v0.3 RPC:   %s%s\n", baseURL, a2aserver.PathV0JSONRPC)
		logf("  v0.3 REST:  %s%s...\n", baseURL, a2aserver.PathV1RESTPrefix)
	}
	if grpcAddr := srv.GRPCAddr(); grpcAddr != "" {
		logf("  gRPC:       %s\n", grpcAddr)
	}
	logf("  Data dir:   %s\n", settings.A2aServerDataDir)
	authStatus := "disabled"
	if len(card.SecuritySchemes) > 0 {
		authStatus = "enabled"
	}
	logf("  Auth:       %s\n", authStatus)
	p.Flush()

	if err := srv.Serve(ctx); err != nil {
		return fmt.Errorf("A2A server exited with error: %w", err)
	}
	p.Log("A2A server shut down gracefully\n")
	return nil
}

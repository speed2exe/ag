// Package a2aserver exposes an ag app.Runtime as an A2A (Agent2Agent) protocol
// server supporting JSON-RPC, HTTP+JSON REST, optional gRPC, and optional v0.3
// compatibility endpoints.
package a2aserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	a2agrpcv0 "github.com/a2aproject/a2a-go/v2/a2agrpc/v0"
	a2agrpcv1 "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/limiter"
	"github.com/a2aproject/a2a-go/v2/a2asrv/push"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
	a2aclient "github.com/speed2exe/ag/tool/a2a"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	pathJSONRPC           = "/jsonrpc"
	pathV0JSONRPC         = "/v0/jsonrpc"
	httpReadHeaderTimeout = 30 * time.Second
	httpIdleTimeout       = 120 * time.Second
	shutdownTimeout       = 10 * time.Second
	maxRequestBodyBytes   = 16 << 20 // 16 MiB pre-auth request limit
)

// Server runs an A2A-compliant server backed by an ag Runtime.
type Server struct {
	httpListener net.Listener
	httpServer   *http.Server
	grpcListener net.Listener
	grpcServer   *grpc.Server
	executor     *agentExecutor

	closeOnce sync.Once
}

// New initializes stores, binds network listeners, constructs the AgentCard(s),
// and wires all A2A v1.0 (and optional v0.3 compat / gRPC) handlers.
func New(rt *app.Runtime, logFn func(string)) (_ *Server, err error) {
	if rt == nil || rt.Settings == nil {
		return nil, errors.New("runtime and settings are required")
	}
	cfg := rt.Settings.A2AServer

	authCfg := newAuthConfig(cfg.BearerToken, cfg.APIKey, cfg.APIKeyHeader)

	out := &Server{}
	defer func() {
		if err != nil {
			out.Close()
		}
	}()
	if err := out.listen(cfg); err != nil {
		return nil, err
	}

	httpBaseURL := cmp.Or(
		strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/"),
		"http://"+normalizeListenAddr(out.httpListener.Addr().String()),
	)
	var grpcTarget string
	if out.grpcListener != nil {
		grpcTarget = cmp.Or(strings.TrimSpace(cfg.GrpcURL), normalizeListenAddr(out.grpcListener.Addr().String()))
	}

	agent := rt.NewAgent(app.AgentOptions{
		ExtraTools:               []*tool.Tool{requestInputTool()},
		SubagentExcludedTools:    []string{requestInputToolName},
		ExtraInstructions:        []string{a2aSystemInstruction},
		RestrictSubagentContexts: true,
	})
	publicCard, extendedCard, err := buildAgentCards(cfg, rt.Skills, agent.Tools, httpBaseURL, grpcTarget, authCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build agent card: %w", err)
	}
	var sessions sessionStore
	if rt.Store != nil {
		sessions = rt.Store
	}
	out.executor = newAgentExecutor(agent, sessions, cmp.Or(extendedCard, publicCard).DefaultOutputModes)

	reqHandler, err := newRequestHandler(cfg, authCfg, out.executor, publicCard, extendedCard)
	if err != nil {
		return nil, err
	}

	transportOpts := []a2asrv.TransportOption{
		a2asrv.WithTransportPanicHandler(recoverPanic),
		a2asrv.WithTransportKeepAlive(cfg.KeepAlive),
	}

	out.httpServer = &http.Server{
		Handler:           http.MaxBytesHandler(buildHTTPMux(publicCard, reqHandler, cfg.CompatV0, transportOpts...), maxRequestBodyBytes),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		IdleTimeout:       httpIdleTimeout,
		// WriteTimeout is intentionally 0 so SSE streams are not terminated.
	}

	if out.grpcListener != nil {
		out.grpcServer = newGRPCServer(reqHandler, cfg.CompatV0)
	}
	if logFn != nil {
		logFn(formatStartupSummary(publicCard.Name, out.httpListener.Addr(), grpcTarget, httpBaseURL, cfg.CompatV0, authCfg.enabled()))
	}

	return out, nil
}

// listen binds the HTTP and, if configured, gRPC listeners.
func (s *Server) listen(cfg setting.A2AServerSettings) (err error) {
	if s.httpListener, err = net.Listen("tcp", cfg.Addr); err != nil {
		return fmt.Errorf("failed to listen on HTTP address %q: %w", cfg.Addr, err)
	}
	if cfg.GrpcAddr != "" {
		if s.grpcListener, err = net.Listen("tcp", cfg.GrpcAddr); err != nil {
			return fmt.Errorf("failed to listen on gRPC address %q: %w", cfg.GrpcAddr, err)
		}
	}
	return nil
}

// newRequestHandler wires executor to in-memory task and push stores, behind
// authentication, agent card enforcement and send validation. extendedCard is
// optional.
func newRequestHandler(cfg setting.A2AServerSettings, authCfg authConfig, executor *agentExecutor, publicCard, extendedCard *a2a.AgentCard) (a2asrv.RequestHandler, error) {
	cardEnforcer, err := a2asrv.NewAgentCardEnforcer(cmp.Or(extendedCard, publicCard))
	if err != nil {
		return nil, fmt.Errorf("failed to build agent card enforcer: %w", err)
	}
	interceptors := []a2asrv.CallInterceptor{a2asrv.NewErrorSanitizer()}
	if authCfg.enabled() {
		interceptors = append(interceptors, authCfg)
	}
	interceptors = append(interceptors, cardEnforcer, sendValidator{outputModes: executor.outputModes})

	taskStore := taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{
		Authenticator: authCfg.taskStoreAuthenticator(),
	})
	pushStore := &validatedPushConfigStore{InMemoryPushConfigStore: push.NewInMemoryStore()}
	pushSender := push.NewHTTPPushSender(&push.HTTPSenderConfig{
		AllowPrivateNetworks: cfg.AllowPrivatePush,
	})
	opts := []a2asrv.RequestHandlerOption{
		a2asrv.WithTaskStore(taskStore),
		a2asrv.WithPushNotifications(pushStore, pushSender),
		a2asrv.WithExecutorContextInterceptor(&a2asrv.ReferencedTasksLoader{Store: taskStore}),
		a2asrv.WithExecutionPanicHandler(recoverPanic),
		a2asrv.WithCallInterceptors(interceptors...),
		a2asrv.WithAgentInactivityTimeout(cfg.InactivityTimeout),
		a2asrv.WithConcurrencyConfig(limiter.ConcurrencyConfig{MaxExecutions: cfg.MaxConcurrent}),
	}
	if extendedCard != nil {
		opts = append(opts, a2asrv.WithExtendedAgentCard(extendedCard))
	}
	return a2asrv.NewHandler(executor, opts...), nil
}

func normalizeListenAddr(listenAddr string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return strings.TrimSpace(listenAddr)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func buildHTTPMux(
	publicCard *a2a.AgentCard,
	reqHandler a2asrv.RequestHandler,
	compatV0 bool,
	transportOpts ...a2asrv.TransportOption,
) *http.ServeMux {
	mux := http.NewServeMux()

	var cardHandler http.Handler
	if compatV0 {
		cardHandler = a2asrv.NewAgentCardHandler(a2av0.NewStaticAgentCardProducer(publicCard))
		mux.Handle(a2aclient.LegacyAgentCardPath, cardHandler)
		mux.Handle(pathV0JSONRPC, a2av0.NewJSONRPCHandler(reqHandler, transportOpts...))
		// a2av0.NewRESTHandler mounts its routes under /v1/* directly.
		mux.Handle(a2av0.RESTPathPrefix+"/", a2av0.NewRESTHandler(reqHandler, transportOpts...))
	} else {
		cardHandler = a2asrv.NewStaticAgentCardHandler(publicCard)
	}
	mux.Handle(a2asrv.WellKnownAgentCardPath, cardHandler)

	v1JSONRPC := a2asrv.NewJSONRPCHandler(reqHandler, transportOpts...)
	mux.Handle(pathJSONRPC, v1JSONRPC)
	// Also accept JSON-RPC POSTs at root "/" for clients expecting the canonical root URL.
	mux.Handle("POST /{$}", v1JSONRPC)

	// Fallback to v1.0 HTTP+JSON REST routes.
	mux.Handle("/", a2asrv.NewRESTHandler(reqHandler, transportOpts...))
	return mux
}

// Serve runs the HTTP (and optional gRPC) servers until ctx is canceled or a
// listener encounters a fatal error, then performs graceful shutdown.
func (s *Server) Serve(ctx context.Context) error {
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var httpErr, grpcErr error
	var wg sync.WaitGroup

	wg.Go(func() {
		defer cancel()
		if err := s.httpServer.Serve(s.httpListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			httpErr = fmt.Errorf("HTTP server error: %w", err)
		}
	})

	if s.grpcServer != nil {
		wg.Go(func() {
			defer cancel()
			if err := s.grpcServer.Serve(s.grpcListener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				grpcErr = fmt.Errorf("gRPC server error: %w", err)
			}
		})
	}

	<-serveCtx.Done()
	s.Close()
	wg.Wait()
	return errors.Join(httpErr, grpcErr)
}

// Close stops the server and closes any bound listeners.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		var wg sync.WaitGroup
		if s.executor != nil {
			wg.Go(func() {
				s.executor.shutdown(shutdownCtx)
			})
		}
		if s.httpServer != nil {
			wg.Go(func() {
				if err := s.httpServer.Shutdown(shutdownCtx); err != nil {
					_ = s.httpServer.Close()
				}
			})
		}
		if s.grpcServer != nil {
			wg.Go(func() {
				stop := context.AfterFunc(shutdownCtx, s.grpcServer.Stop)
				defer stop()
				s.grpcServer.GracefulStop()
			})
		}
		wg.Wait()

		// Ensure listeners are closed even if Close() was called before Serve().
		if s.httpListener != nil {
			_ = s.httpListener.Close()
		}
		if s.grpcListener != nil {
			_ = s.grpcListener.Close()
		}
	})
}

func newGRPCServer(reqHandler a2asrv.RequestHandler, compatV0 bool) *grpc.Server {
	s := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxRequestBodyBytes),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (_ any, err error) {
			defer recoverGRPCPanic(&err)
			return handler(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
			defer recoverGRPCPanic(&err)
			return handler(srv, ss)
		}),
	)
	a2agrpcv1.NewHandler(reqHandler).RegisterWith(s)
	if compatV0 {
		a2agrpcv0.NewHandler(reqHandler).RegisterWith(s)
	}
	return s
}

func formatStartupSummary(name string, httpAddr net.Addr, grpcTarget, httpBaseURL string, compatV0, authEnabled bool) string {
	var b strings.Builder
	fmt.Fprintf(&b,
		"A2A server %q listening on %s\n  Agent Card: %s%s\n  JSON-RPC:   %s%s\n  HTTP+JSON:  %s\n",
		name, httpAddr, httpBaseURL, a2asrv.WellKnownAgentCardPath, httpBaseURL, pathJSONRPC, httpBaseURL,
	)
	if compatV0 {
		fmt.Fprintf(&b,
			"  v0.3 Card:  %s%s\n  v0.3 RPC:   %s%s\n  v0.3 REST:  %s%s/...\n",
			httpBaseURL, a2aclient.LegacyAgentCardPath, httpBaseURL, pathV0JSONRPC, httpBaseURL, a2av0.RESTPathPrefix,
		)
	}
	if grpcTarget != "" {
		fmt.Fprintf(&b, "  gRPC:       %s\n", grpcTarget)
	}
	authStatus := "disabled"
	if authEnabled {
		authStatus = "enabled"
	}
	fmt.Fprintf(&b, "  Auth:       %s\n", authStatus)
	return b.String()
}

func recoverPanic(r any) error {
	slog.Error("a2aserver: recovered panic", "panic", r, "stack", string(debug.Stack()))
	return a2a.ErrInternalError
}

func recoverGRPCPanic(errp *error) {
	if r := recover(); r != nil {
		_ = recoverPanic(r)
		*errp = status.Error(codes.Internal, "internal server error")
	}
}

// validatedPushConfigStore wraps push.InMemoryPushConfigStore with strict
// http/https URL validation.
type validatedPushConfigStore struct {
	*push.InMemoryPushConfigStore
}

func (s *validatedPushConfigStore) Save(ctx context.Context, taskID a2a.TaskID, cfg *a2a.PushConfig) (*a2a.PushConfig, error) {
	if cfg != nil {
		if u, err := url.Parse(cfg.URL); err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("%w: invalid push config endpoint URL %q: must be an http or https URL with a host", a2a.ErrInvalidParams, cfg.URL)
		}
	}
	return s.InMemoryPushConfigStore.Save(ctx, taskID, cfg)
}

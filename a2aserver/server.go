// Package a2aserver exposes an ag app.Runtime as an A2A (Agent2Agent) protocol
// server supporting JSON-RPC, HTTP+JSON REST, optional gRPC, and optional v0.3
// compatibility endpoints.
//
// JSON encoding note: a2a-go types implement encoding/json v1 custom marshalers
// and must be serialized with stdlib encoding/json (aliased as stdjson), while
// internal ag maps/structs use encoding/json/v2.
package a2aserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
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
	"github.com/speed2exe/ag/internal/a2acompat"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// HTTP route paths mounted by Server.
const (
	PathJSONRPC         = "/jsonrpc"
	PathLegacyAgentCard = a2acompat.LegacyAgentCardPath
	PathV0JSONRPC       = "/v0/jsonrpc"
	PathV1RESTPrefix    = "/v1/"
)

const (
	httpReadHeaderTimeout   = 30 * time.Second
	httpIdleTimeout         = 120 * time.Second
	shutdownTimeout         = 10 * time.Second
	maxHTTPRequestBodyBytes = 16 << 20 // 16 MiB pre-auth body limit
	maxReferenceTasks       = 16
)

// Server runs an A2A-compliant server backed by an ag Runtime.
type Server struct {
	publicCard  *a2a.AgentCard
	httpBaseURL string

	httpListener net.Listener
	httpServer   *http.Server
	grpcListener net.Listener
	grpcServer   *grpc.Server
	executor     *agentExecutor

	closeOnce sync.Once
	closed    chan struct{}
}

// New initializes persistent stores, binds network listeners, constructs the
// AgentCard(s), and wires all A2A v1.0 (and optional v0.3 compat / gRPC) handlers.
func New(rt *app.Runtime) (srv *Server, err error) {
	if rt == nil || rt.Settings == nil {
		return nil, errors.New("runtime and settings are required")
	}
	s := rt.Settings

	authCfg := authConfig{
		bearerToken:  strings.TrimSpace(s.A2aServerBearerToken),
		apiKey:       strings.TrimSpace(s.A2aServerApiKey),
		apiKeyHeader: cmp.Or(strings.TrimSpace(s.A2aServerApiKeyHeader), defaultAPIKeyHeader),
	}

	taskStore, err := newFileTaskStore(filepath.Join(s.A2aServerDataDir, "tasks"), authCfg.enabled())
	if err != nil {
		return nil, fmt.Errorf("failed to initialize A2A task store: %w", err)
	}
	pushStore, err := newFilePushConfigStore(filepath.Join(s.A2aServerDataDir, "push_configs"))
	if err != nil {
		return nil, fmt.Errorf("failed to initialize A2A push config store: %w", err)
	}
	contextMap, err := newContextMapStore(filepath.Join(s.A2aServerDataDir, "contexts.json"))
	if err != nil {
		return nil, fmt.Errorf("failed to initialize A2A context store: %w", err)
	}

	var httpLn, grpcLn net.Listener
	defer func() {
		if err == nil {
			return
		}
		if httpLn != nil {
			_ = httpLn.Close()
		}
		if grpcLn != nil {
			_ = grpcLn.Close()
		}
	}()
	httpLn, err = net.Listen("tcp", s.A2aServerAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on HTTP address %q: %w", s.A2aServerAddr, err)
	}
	if s.A2aServerGrpcAddr != "" {
		grpcLn, err = net.Listen("tcp", s.A2aServerGrpcAddr)
		if err != nil {
			return nil, fmt.Errorf("failed to listen on gRPC address %q: %w", s.A2aServerGrpcAddr, err)
		}
	}

	httpBaseURL := strings.TrimRight(strings.TrimSpace(s.A2aServerPublicURL), "/")
	if httpBaseURL == "" {
		httpBaseURL = "http://" + normalizeListenAddr(httpLn.Addr().String())
	}
	grpcTarget := strings.TrimSpace(s.A2aServerGrpcURL)
	if grpcTarget == "" && grpcLn != nil {
		grpcTarget = normalizeListenAddr(grpcLn.Addr().String())
	}

	agent := rt.NewAgent(app.AgentOptions{
		ExtraTools:               []*tool.Tool{requestInputTool()},
		SubagentExcludedTools:    []string{requestInputToolName},
		ExtraInstructions:        []string{a2aSystemInstruction},
		RestrictSubagentContexts: true,
	})
	publicCard, extendedCard, err := buildAgentCards(s, rt.Skills, agent.Tools, httpBaseURL, grpcTarget, authCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build agent card: %w", err)
	}
	effectiveCard := cmp.Or(extendedCard, publicCard)
	executor := newAgentExecutor(agent, contextMap, effectiveCard.DefaultOutputModes)

	reqHandler, err := buildRequestHandler(s, executor, effectiveCard, extendedCard, authCfg, taskStore, pushStore)
	if err != nil {
		return nil, err
	}

	transportOpts := []a2asrv.TransportOption{
		a2asrv.WithTransportPanicHandler(recoverPanic),
	}
	if s.A2aServerKeepAlive > 0 {
		transportOpts = append(transportOpts, a2asrv.WithTransportKeepAlive(s.A2aServerKeepAlive))
	}

	httpSrv := &http.Server{
		Handler:           http.MaxBytesHandler(buildHTTPMux(publicCard, reqHandler, s.A2aServerCompatV0, transportOpts...), maxHTTPRequestBodyBytes),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		IdleTimeout:       httpIdleTimeout,
		// WriteTimeout is intentionally 0 so SSE streams are not terminated.
	}

	var grpcSrv *grpc.Server
	if grpcLn != nil {
		grpcSrv = grpc.NewServer(
			grpc.MaxRecvMsgSize(maxHTTPRequestBodyBytes),
			grpc.UnaryInterceptor(grpcUnaryPanicRecovery),
			grpc.StreamInterceptor(grpcStreamPanicRecovery),
		)
		a2agrpcv1.NewHandler(reqHandler).RegisterWith(grpcSrv)
		if s.A2aServerCompatV0 {
			a2agrpcv0.NewHandler(reqHandler).RegisterWith(grpcSrv)
		}
	}

	return &Server{
		publicCard:   publicCard,
		httpBaseURL:  httpBaseURL,
		httpListener: httpLn,
		httpServer:   httpSrv,
		grpcListener: grpcLn,
		grpcServer:   grpcSrv,
		executor:     executor,
		closed:       make(chan struct{}),
	}, nil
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

func buildRequestHandler(
	s *setting.Settings,
	executor *agentExecutor,
	effectiveCard *a2a.AgentCard,
	extendedCard *a2a.AgentCard,
	authCfg authConfig,
	taskStore *fileTaskStore,
	pushStore *filePushConfigStore,
) (a2asrv.RequestHandler, error) {
	cardEnforcer, err := a2asrv.NewAgentCardEnforcer(effectiveCard)
	if err != nil {
		return nil, fmt.Errorf("failed to build agent card enforcer: %w", err)
	}

	interceptors := []a2asrv.CallInterceptor{
		a2asrv.NewErrorSanitizer(),
	}
	if authCfg.enabled() {
		interceptors = append(interceptors, &authInterceptor{cfg: authCfg})
	}
	interceptors = append(interceptors,
		cardEnforcer,
		&sendValidationInterceptor{outputModes: executor.outputModes},
	)

	pushSender := push.NewHTTPPushSender(&push.HTTPSenderConfig{
		AllowPrivateNetworks: s.A2aServerAllowPrivatePush,
	})

	handlerOpts := []a2asrv.RequestHandlerOption{
		a2asrv.WithTaskStore(taskStore),
		a2asrv.WithPushNotifications(pushStore, pushSender),
		a2asrv.WithExecutorContextInterceptor(&cappedReferencedTasksLoader{
			store: taskStore,
			limit: maxReferenceTasks,
		}),
		a2asrv.WithExecutionPanicHandler(recoverPanic),
		a2asrv.WithCallInterceptors(interceptors...),
	}
	if extendedCard != nil {
		handlerOpts = append(handlerOpts, a2asrv.WithExtendedAgentCard(extendedCard))
	}
	if s.A2aServerInactivityTimeout > 0 {
		handlerOpts = append(handlerOpts, a2asrv.WithAgentInactivityTimeout(s.A2aServerInactivityTimeout))
	}
	if s.A2aServerMaxConcurrent > 0 {
		handlerOpts = append(handlerOpts, a2asrv.WithConcurrencyConfig(limiter.ConcurrencyConfig{
			MaxExecutions: s.A2aServerMaxConcurrent,
		}))
	}

	return a2asrv.NewHandler(executor, handlerOpts...), nil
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
	} else {
		cardHandler = a2asrv.NewStaticAgentCardHandler(publicCard)
	}
	mux.Handle(a2asrv.WellKnownAgentCardPath, cardHandler)

	v1JSONRPC := a2asrv.NewJSONRPCHandler(reqHandler, transportOpts...)
	v1REST := a2asrv.NewRESTHandler(reqHandler, transportOpts...)

	mux.Handle(PathJSONRPC, v1JSONRPC)
	// Also accept JSON-RPC POSTs at root "/" for clients expecting the canonical root URL.
	mux.Handle("POST /{$}", v1JSONRPC)

	if compatV0 {
		mux.Handle(PathLegacyAgentCard, cardHandler)
		mux.Handle(PathV0JSONRPC, a2av0.NewJSONRPCHandler(reqHandler, transportOpts...))
		// a2av0.NewRESTHandler mounts its routes under /v1/* directly.
		mux.Handle(PathV1RESTPrefix, a2av0.NewRESTHandler(reqHandler, transportOpts...))
	}

	// Fallback to v1.0 HTTP+JSON REST routes.
	mux.Handle("/", v1REST)
	return mux
}

// HTTPAddr returns the bound TCP address of the HTTP listener.
func (s *Server) HTTPAddr() string {
	if s.httpListener == nil {
		return ""
	}
	return s.httpListener.Addr().String()
}

// HTTPBaseURL returns the public HTTP base URL advertised in the AgentCard.
func (s *Server) HTTPBaseURL() string {
	return s.httpBaseURL
}

// GRPCAddr returns the bound TCP address of the gRPC listener, or "" if disabled.
func (s *Server) GRPCAddr() string {
	if s.grpcListener == nil {
		return ""
	}
	return s.grpcListener.Addr().String()
}

// PublicCard returns a deep copy of the public AgentCard served at
// /.well-known/agent-card.json.
func (s *Server) PublicCard() *a2a.AgentCard {
	cp, err := deepCopyA2A(s.publicCard)
	if err != nil {
		return s.publicCard
	}
	return cp
}

// Serve runs the HTTP (and optional gRPC) servers until ctx is canceled or a
// listener encounters a fatal error, then performs graceful shutdown.
func (s *Server) Serve(ctx context.Context) error {
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var httpErr, grpcErr error
	var wg sync.WaitGroup

	wg.Go(func() {
		if err := s.httpServer.Serve(s.httpListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			httpErr = fmt.Errorf("HTTP server error: %w", err)
			cancel()
		}
	})

	if s.grpcServer != nil && s.grpcListener != nil {
		wg.Go(func() {
			if err := s.grpcServer.Serve(s.grpcListener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				grpcErr = fmt.Errorf("gRPC server error: %w", err)
				cancel()
			}
		})
	}

	select {
	case <-serveCtx.Done():
	case <-s.closed:
	}
	s.shutdown()
	wg.Wait()
	return errors.Join(httpErr, grpcErr)
}

// Close stops the server and closes any bound listeners.
func (s *Server) Close() error {
	s.shutdown()
	return nil
}

func (s *Server) shutdown() {
	s.closeOnce.Do(func() {
		defer func() {
			if s.closed != nil {
				close(s.closed)
			}
		}()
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

func recoverPanic(r any) error {
	log.Errorf("a2aserver: recovered panic: %v\n%s", r, debug.Stack())
	return a2a.ErrInternalError
}

func recoverGRPCPanic(errp *error) {
	if r := recover(); r != nil {
		_ = recoverPanic(r)
		*errp = status.Error(codes.Internal, "internal server error")
	}
}

func grpcUnaryPanicRecovery(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer recoverGRPCPanic(&err)
	return handler(ctx, req)
}

func grpcStreamPanicRecovery(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer recoverGRPCPanic(&err)
	return handler(srv, ss)
}

// cappedReferencedTasksLoader implements a2asrv.ExecutorContextInterceptor to
// deduplicate and load up to limit referenced tasks into execCtx.RelatedTasks
// without mutating execCtx.Message.ReferenceTasks.
type cappedReferencedTasksLoader struct {
	store taskstore.Store
	limit int
}

var _ a2asrv.ExecutorContextInterceptor = (*cappedReferencedTasksLoader)(nil)

func (c *cappedReferencedTasksLoader) Intercept(ctx context.Context, execCtx *a2asrv.ExecutorContext) (context.Context, error) {
	if execCtx == nil || execCtx.Message == nil || len(execCtx.Message.ReferenceTasks) == 0 || c.store == nil || c.limit <= 0 {
		return ctx, nil
	}
	capHint := min(len(execCtx.Message.ReferenceTasks), c.limit)
	seen := make(map[a2a.TaskID]bool, capHint)
	tasks := make([]*a2a.Task, 0, capHint)
	for _, id := range execCtx.Message.ReferenceTasks {
		if id == "" || seen[id] {
			continue
		}
		if len(seen) >= c.limit {
			break
		}
		seen[id] = true
		if stored, err := c.store.Get(ctx, id); err == nil && stored != nil && stored.Task != nil {
			tasks = append(tasks, stored.Task)
		}
	}
	if len(tasks) > 0 {
		execCtx.RelatedTasks = tasks
	}
	return ctx, nil
}

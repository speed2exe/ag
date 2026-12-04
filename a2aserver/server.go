package a2aserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/speed2exe/ag/app"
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
	PathLegacyAgentCard = "/.well-known/agent.json"
	PathV0JSONRPC       = "/v0/jsonrpc"
	PathV1RESTPrefix    = "/v1/"
)

const (
	httpReadHeaderTimeout = 30 * time.Second
	httpIdleTimeout       = 120 * time.Second
	shutdownTimeout       = 10 * time.Second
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
}

// New initializes persistent stores, binds network listeners, constructs the
// AgentCard(s), and wires all A2A v1.0 (and optional v0.3 compat / gRPC) handlers.
func New(rt *app.Runtime) (*Server, error) {
	if rt == nil || rt.Settings == nil {
		return nil, errors.New("runtime and settings are required")
	}
	s := rt.Settings

	authCfg := authConfig{
		bearerToken:  strings.TrimSpace(s.A2aServerBearerToken),
		apiKey:       strings.TrimSpace(s.A2aServerApiKey),
		apiKeyHeader: s.A2aServerApiKeyHeader,
	}

	taskStore, pushStore, contextMap, err := initStores(s.A2aServerDataDir, authCfg.enabled())
	if err != nil {
		return nil, err
	}

	httpLn, grpcLn, err := bindListeners(s.A2aServerAddr, s.A2aServerGrpcAddr)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if ok {
			return
		}
		_ = httpLn.Close()
		if grpcLn != nil {
			_ = grpcLn.Close()
		}
	}()

	httpBaseURL := strings.TrimRight(strings.TrimSpace(s.A2aServerPublicURL), "/")
	if httpBaseURL == "" {
		httpBaseURL = defaultHTTPURL(httpLn.Addr().String())
	}
	grpcTarget := strings.TrimSpace(s.A2aServerGrpcURL)
	if grpcTarget == "" && grpcLn != nil {
		grpcTarget = defaultGRPCURL(grpcLn.Addr().String())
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
	effectiveCard := publicCard
	if extendedCard != nil {
		effectiveCard = extendedCard
	}
	var hasContext func(string) bool
	if rt.Store != nil {
		hasContext = func(id string) bool {
			ok, err := rt.Store.HasContext(id)
			return err == nil && ok
		}
	}
	executor := newAgentExecutor(agent, contextMap, effectiveCard.DefaultOutputModes, hasContext)

	reqHandler, err := buildRequestHandler(s, executor, publicCard, extendedCard, authCfg, taskStore, pushStore)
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
		Handler:           maxBodyBytesMiddleware(maxHTTPRequestBodyBytes, buildHTTPMux(publicCard, reqHandler, s.A2aServerCompatV0, transportOpts...)),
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

	ok = true
	return &Server{
		publicCard:   publicCard,
		httpBaseURL:  httpBaseURL,
		httpListener: httpLn,
		httpServer:   httpSrv,
		grpcListener: grpcLn,
		grpcServer:   grpcSrv,
		executor:     executor,
	}, nil
}

func recoverPanic(r any) error {
	log.Errorf("a2aserver: recovered panic: %v\n%s", r, string(debug.Stack()))
	return a2a.ErrInternalError
}

func grpcUnaryPanicRecovery(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			_ = recoverPanic(r)
			err = status.Error(codes.Internal, "internal server error")
		}
	}()
	return handler(ctx, req)
}

func grpcStreamPanicRecovery(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			_ = recoverPanic(r)
			err = status.Error(codes.Internal, "internal server error")
		}
	}()
	return handler(srv, ss)
}

// sendValidationInterceptor validates SendMessage / SendStreamingMessage
// parameters (output modes, message parts, non-empty content) before a2asrv
// mutates any stored task (preventing bad follow-up requests from failing
// paused input-required tasks).
type sendValidationInterceptor struct {
	a2asrv.PassthroughCallInterceptor
	outputModes []string
}

func (v *sendValidationInterceptor) Before(ctx context.Context, _ *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	if req == nil {
		return ctx, nil, nil
	}
	sendReq, ok := req.Payload.(*a2a.SendMessageRequest)
	if !ok || sendReq == nil {
		return ctx, nil, nil
	}
	if sendReq.Message == nil {
		return ctx, nil, fmt.Errorf("missing message: %w", a2a.ErrInvalidParams)
	}
	var accepted []string
	if sendReq.Config != nil {
		accepted = sendReq.Config.AcceptedOutputModes
	}
	if _, err := negotiateOutputMode(v.outputModes, accepted); err != nil {
		return ctx, nil, err
	}
	txt, err := formatMessageParts(sendReq.Message.Parts)
	if err != nil {
		return ctx, nil, err
	}
	if txt == "" && len(sendReq.Message.Metadata) == 0 && len(sendReq.Metadata) == 0 && !hasNonEmptyReferenceTask(sendReq.Message.ReferenceTasks) {
		return ctx, nil, fmt.Errorf("message contains no supported content: %w", a2a.ErrInvalidParams)
	}
	return ctx, nil, nil
}

func hasNonEmptyReferenceTask(ids []a2a.TaskID) bool {
	for _, id := range ids {
		if id != "" {
			return true
		}
	}
	return false
}

// cappedReferencedTasksLoader wraps a2asrv.ReferencedTasksLoader to deduplicate
// and cap referenced task IDs without mutating execCtx.Message.ReferenceTasks.
type cappedReferencedTasksLoader struct {
	loader *a2asrv.ReferencedTasksLoader
	limit  int
}

var _ a2asrv.ExecutorContextInterceptor = (*cappedReferencedTasksLoader)(nil)

func (c *cappedReferencedTasksLoader) Intercept(ctx context.Context, execCtx *a2asrv.ExecutorContext) (context.Context, error) {
	if execCtx == nil || execCtx.Message == nil || len(execCtx.Message.ReferenceTasks) == 0 {
		return ctx, nil
	}
	dedup := dedupReferenceTasks(execCtx.Message.ReferenceTasks, c.limit)
	if len(dedup) == 0 {
		return ctx, nil
	}
	msgCopy := *execCtx.Message
	msgCopy.ReferenceTasks = dedup
	ctxCopy := *execCtx
	ctxCopy.Message = &msgCopy
	nextCtx, err := c.loader.Intercept(ctx, &ctxCopy)
	if err != nil {
		return nextCtx, err
	}
	execCtx.RelatedTasks = ctxCopy.RelatedTasks
	return nextCtx, nil
}

func dedupReferenceTasks(ids []a2a.TaskID, limit int) []a2a.TaskID {
	if len(ids) == 0 || limit <= 0 {
		return nil
	}
	seen := make(map[a2a.TaskID]bool, min(len(ids), limit))
	dedup := make([]a2a.TaskID, 0, min(len(ids), limit))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		dedup = append(dedup, id)
		if len(dedup) >= limit {
			break
		}
	}
	return dedup
}

const maxHTTPRequestBodyBytes = 16 << 20 // 16 MiB pre-auth body limit

func maxBodyBytesMiddleware(limit int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func initStores(dataDir string, requireAuth bool) (*fileTaskStore, *filePushConfigStore, *contextMapStore, error) {
	taskStore, err := newFileTaskStore(filepath.Join(dataDir, "tasks"), &fileTaskStoreConfig{requireAuth: requireAuth})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to initialize A2A task store: %w", err)
	}
	pushStore, err := newFilePushConfigStore(filepath.Join(dataDir, "push_configs"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to initialize A2A push config store: %w", err)
	}
	contextMap, err := newContextMapStore(filepath.Join(dataDir, "contexts.json"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to initialize A2A context store: %w", err)
	}
	return taskStore, pushStore, contextMap, nil
}

func bindListeners(httpAddr, grpcAddr string) (httpLn, grpcLn net.Listener, err error) {
	httpLn, err = net.Listen("tcp", httpAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to listen on HTTP address %q: %w", httpAddr, err)
	}
	if grpcAddr != "" {
		grpcLn, err = net.Listen("tcp", grpcAddr)
		if err != nil {
			_ = httpLn.Close()
			return nil, nil, fmt.Errorf("failed to listen on gRPC address %q: %w", grpcAddr, err)
		}
	}
	return httpLn, grpcLn, nil
}

func normalizeListenAddr(listenAddr string) (string, bool) {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "", false
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), true
}

func defaultHTTPURL(listenAddr string) string {
	if addr, ok := normalizeListenAddr(listenAddr); ok {
		return "http://" + addr
	}
	if strings.HasPrefix(listenAddr, "http://") || strings.HasPrefix(listenAddr, "https://") {
		return strings.TrimRight(listenAddr, "/")
	}
	return "http://127.0.0.1:8080"
}

func defaultGRPCURL(listenAddr string) string {
	if addr, ok := normalizeListenAddr(listenAddr); ok {
		return addr
	}
	return strings.TrimSpace(listenAddr)
}

func buildRequestHandler(
	s *setting.Settings,
	executor *agentExecutor,
	publicCard *a2a.AgentCard,
	extendedCard *a2a.AgentCard,
	authCfg authConfig,
	taskStore *fileTaskStore,
	pushStore *filePushConfigStore,
) (a2asrv.RequestHandler, error) {
	enforcedCard := publicCard
	if extendedCard != nil {
		enforcedCard = extendedCard
	}
	cardEnforcer, err := a2asrv.NewAgentCardEnforcer(enforcedCard)
	if err != nil {
		return nil, fmt.Errorf("failed to build agent card enforcer: %w", err)
	}

	interceptors := []a2asrv.CallInterceptor{
		a2asrv.NewErrorSanitizer(),
	}
	if authCfg.enabled() {
		interceptors = append(interceptors, newAuthInterceptor(authCfg))
	}
	interceptors = append(interceptors,
		cardEnforcer,
		&sendValidationInterceptor{outputModes: executor.outputModes},
	)

	pushSender := push.NewHTTPPushSender(&push.HTTPSenderConfig{
		AllowPrivateNetworks: s.A2aServerAllowPrivatePush,
	})

	handlerOpts := []a2asrv.RequestHandlerOption{
		a2asrv.WithLogger(slog.Default()),
		a2asrv.WithTaskStore(taskStore),
		a2asrv.WithPushNotifications(pushStore, pushSender),
		a2asrv.WithExecutorContextInterceptor(&cappedReferencedTasksLoader{
			loader: &a2asrv.ReferencedTasksLoader{Store: taskStore},
			limit:  maxReferenceTasks,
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

	// Fallback to v1.0 HTTP+JSON REST routes (/message:send, /message:stream,
	// /tasks, /tasks/{id}, /tasks/{id}:cancel, /tasks/{id}:subscribe,
	// /tasks/{id}/pushNotificationConfigs, /extendedAgentCard).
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

// PublicCard returns the public AgentCard served at /.well-known/agent-card.json.
func (s *Server) PublicCard() *a2a.AgentCard {
	return s.publicCard
}

// Serve runs the HTTP (and optional gRPC) servers until ctx is canceled or a
// listener encounters a fatal error, then performs graceful shutdown.
func (s *Server) Serve(ctx context.Context) error {
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, 2)
	var wg sync.WaitGroup

	wg.Go(func() {
		if err := s.httpServer.Serve(s.httpListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("HTTP server error: %w", err)
			cancel()
		}
	})

	if s.grpcServer != nil && s.grpcListener != nil {
		wg.Go(func() {
			if err := s.grpcServer.Serve(s.grpcListener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				errCh <- fmt.Errorf("gRPC server error: %w", err)
				cancel()
			}
		})
	}

	<-serveCtx.Done()
	s.shutdown()
	wg.Wait()
	close(errCh)

	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Close stops the server and closes any bound listeners.
func (s *Server) Close() error {
	s.shutdown()
	return nil
}

func (s *Server) shutdown() {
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

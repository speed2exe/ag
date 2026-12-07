package a2aserver

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"slices"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/speed2exe/ag/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxHTTPRequestBodyBytes = 16 << 20 // 16 MiB pre-auth body limit

type validatedSendKey struct{}

type validatedSend struct {
	outputMediaType string
	messageText     string
}

func withValidatedSend(ctx context.Context, v validatedSend) context.Context {
	return context.WithValue(ctx, validatedSendKey{}, v)
}

func validatedSendFrom(ctx context.Context) (validatedSend, bool) {
	v, ok := ctx.Value(validatedSendKey{}).(validatedSend)
	return v, ok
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
// paused input-required tasks), and stashes the negotiated output mode and
// formatted message parts in ctx to avoid duplicate work during Execute.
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
	outputMediaType, err := negotiateOutputMode(v.outputModes, accepted)
	if err != nil {
		return ctx, nil, err
	}
	txt, err := formatMessageParts(sendReq.Message.Parts)
	if err != nil {
		return ctx, nil, err
	}
	hasRef := slices.ContainsFunc(sendReq.Message.ReferenceTasks, func(id a2a.TaskID) bool { return id != "" })
	if txt == "" && len(sendReq.Message.Metadata) == 0 && len(sendReq.Metadata) == 0 && !hasRef {
		return ctx, nil, fmt.Errorf("message contains no supported content: %w", a2a.ErrInvalidParams)
	}
	ctx = withValidatedSend(ctx, validatedSend{
		outputMediaType: outputMediaType,
		messageText:     txt,
	})
	return ctx, nil, nil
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
		stored, err := c.store.Get(ctx, id)
		if err != nil {
			continue
		}
		if stored != nil && stored.Task != nil {
			tasks = append(tasks, stored.Task)
		}
	}
	if len(tasks) > 0 {
		execCtx.RelatedTasks = tasks
	}
	return ctx, nil
}

func maxBodyBytesMiddleware(limit int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

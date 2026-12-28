package a2aserver

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/app"
)

const a2aSessionPrefix = "a2a:"

const a2aSystemInstruction = `You are serving requests over the A2A (Agent2Agent) protocol.
- Provide clear, self-contained responses to the caller's request.
- If you need clarification, confirmation, or missing information from the caller before you can complete the task, call the ` + requestInputToolName + ` tool with the exact question to pause the task in input-required state so the caller can reply on the same task.`

var errServerShuttingDown = errors.New("server shutting down")

// sessionStore maps A2A session keys to persisted ag conversation context IDs.
type sessionStore interface {
	GetSession(key string) (string, error)
	SaveSession(key, contextId string) error
}

type activeRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// agentExecutor adapts an app.Agent to a2asrv.AgentExecutor.
type agentExecutor struct {
	agent       *app.Agent
	outputModes []string
	sessions    sessionStore
	ctxLocks    keyedLock

	mu           sync.Mutex
	shuttingDown bool
	active       map[a2a.TaskID]*activeRun
}

var _ a2asrv.AgentExecutor = (*agentExecutor)(nil)

func newAgentExecutor(
	agent *app.Agent,
	sessions sessionStore,
	outputModes []string,
) *agentExecutor {
	return &agentExecutor{
		agent:       agent,
		outputModes: parseOutputModes(outputModes),
		sessions:    sessions,
		active:      make(map[a2a.TaskID]*activeRun),
	}
}

// Execute runs one agent turn for execCtx and emits A2A lifecycle, artifact,
// and status update events.
func (e *agentExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		e.execute(ctx, execCtx, yield)
	}
}

func (e *agentExecutor) execute(ctx context.Context, execCtx *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
	runCtx, cleanupRun, err := e.startRun(ctx, execCtx.TaskID)
	if err != nil {
		yield(nil, err)
		return
	}
	defer cleanupRun()

	var outputMediaType, msgText string
	if ps, ok := ctx.Value(preparedSendKey{}).(preparedSend); ok {
		outputMediaType, msgText = ps.outputMediaType, ps.msgText
	} else {
		var err error
		outputMediaType, msgText, err = prepareSend(e.outputModes, execCtx.AcceptedOutputModes, execCtx.Message)
		if err != nil {
			yield(nil, err)
			return
		}
	}
	prompt, err := assemblePrompt(execCtx, msgText)
	if err != nil {
		yield(nil, err)
		return
	}

	streamCtx, cancelStream := context.WithCancel(runCtx)
	defer cancelStream()
	sink := &artifactSink{
		runCtx:          runCtx,
		cancelStream:    cancelStream,
		execCtx:         execCtx,
		outputMediaType: outputMediaType,
		yield:           yield,
	}

	taskSubmitted := execCtx.StoredTask != nil
	defer func() {
		if sink.stopped || runCtx.Err() == nil {
			return
		}
		if errors.Is(context.Cause(runCtx), errServerShuttingDown) {
			if !taskSubmitted {
				yield(nil, errServerShuttingDown)
				return
			}
			if sink.closeStartedArtifact() {
				sink.emitFinal(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil))
			}
			return
		}
		if ctx.Err() == nil {
			sink.closeStartedArtifact()
		}
	}()

	if !taskSubmitted {
		if runCtx.Err() != nil {
			return
		}
		submitted := a2a.NewSubmittedTask(execCtx, execCtx.Message)
		submitted.Status.Timestamp = new(time.Now().UTC().Truncate(time.Millisecond))
		if !sink.emit(submitted) {
			return
		}
		taskSubmitted = true
	}

	// Serialize turns per context before transitioning from submitted to working.
	sessionKey := a2aSessionPrefix + scopedContextKey(ctx, execCtx.ContextID)
	unlock, err := e.ctxLocks.lock(runCtx, sessionKey)
	if err != nil {
		return
	}
	defer unlock()
	if runCtx.Err() != nil || !sink.emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil)) {
		return
	}

	var prevAgCtxID string
	var sessionLoadErr error
	if e.sessions != nil {
		if prevAgCtxID, sessionLoadErr = e.sessions.GetSession(sessionKey); sessionLoadErr != nil {
			slog.Warn("a2aserver: failed to load context mapping", "contextID", execCtx.ContextID, "err", sessionLoadErr)
		}
	}

	genCtx := context.WithValue(streamCtx, inputRequestKey{}, sink.recordInputRequest)
	nextAgCtxID := e.agent.Run(genCtx, prevAgCtxID, prompt, sink.handle)
	if runCtx.Err() != nil || sink.stopped {
		return
	}

	// Skip SaveSession when GetSession failed so a transient error does not orphan prior history.
	if sessionLoadErr == nil && sink.err == nil && nextAgCtxID != "" && e.sessions != nil {
		if err := e.sessions.SaveSession(sessionKey, nextAgCtxID); err != nil {
			slog.Warn("a2aserver: failed to persist context mapping", "contextID", execCtx.ContextID, "agCtxID", nextAgCtxID, "err", err)
		}
	}
	sink.conclude()
}

// Cancel stops any active execution for execCtx.TaskID and emits TaskStateCanceled.
func (e *agentExecutor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		e.mu.Lock()
		run := e.active[execCtx.TaskID]
		e.mu.Unlock()
		if run != nil {
			run.cancel(nil)
			select {
			case <-run.done:
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func (e *agentExecutor) startRun(ctx context.Context, taskID a2a.TaskID) (context.Context, func(), error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shuttingDown {
		return nil, nil, errServerShuttingDown
	}
	if e.active[taskID] != nil {
		return nil, nil, fmt.Errorf("task %q is already executing", taskID)
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	run := &activeRun{cancel: cancel, done: make(chan struct{})}
	e.active[taskID] = run
	return runCtx, func() {
		cancel(nil)
		e.mu.Lock()
		delete(e.active, taskID)
		e.mu.Unlock()
		close(run.done)
	}, nil
}

// shutdown rejects new executions, cancels all active runs, and waits for them
// to drain until ctx expires.
func (e *agentExecutor) shutdown(ctx context.Context) {
	e.mu.Lock()
	e.shuttingDown = true
	runs := slices.Collect(maps.Values(e.active))
	e.mu.Unlock()

	for _, run := range runs {
		run.cancel(errServerShuttingDown)
	}
	for _, run := range runs {
		select {
		case <-run.done:
		case <-ctx.Done():
			return
		}
	}
}

// scopedContextKey isolates A2A context mappings and locks per authenticated
// principal so distinct auth schemes/users cannot access or overwrite each
// other's conversation history.
func scopedContextKey(ctx context.Context, contextID string) string {
	if user := authenticatedUser(ctx); user != "" {
		return user + "\x00" + contextID
	}
	return contextID
}

type keyedLockEntry struct {
	ch   chan struct{}
	refs int
}

// keyedLock provides serialized per-key context-aware mutual exclusion so operations
// on the same key are serialized without blocking unrelated keys or waking all
// waiters on release.
type keyedLock struct {
	mu      sync.Mutex
	entries map[string]*keyedLockEntry
}

func (k *keyedLock) lock(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k.mu.Lock()
	if k.entries == nil {
		k.entries = make(map[string]*keyedLockEntry)
	}
	entry := k.entries[key]
	if entry == nil {
		entry = &keyedLockEntry{ch: make(chan struct{}, 1)}
		entry.ch <- struct{}{}
		k.entries[key] = entry
	}
	entry.refs++
	k.mu.Unlock()

	releaseRef := func() {
		k.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(k.entries, key)
		}
		k.mu.Unlock()
	}

	select {
	case <-entry.ch:
		return sync.OnceFunc(func() {
			entry.ch <- struct{}{}
			releaseRef()
		}), nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

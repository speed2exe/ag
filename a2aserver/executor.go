package a2aserver

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
)

const (
	defaultArtifactName   = "response"
	defaultOutputMimeType = "text/plain"
	jsonOutputMimeType    = "application/json"
	maxJSONBufferBytes    = 16 << 20 // 16 MiB
	artifactFlushBytes    = 4 << 10  // 4 KiB coalescing threshold
	artifactFlushInterval = 150 * time.Millisecond
	genericFailureMessage = "agent execution failed"
)

const a2aSystemInstruction = `You are serving requests over the A2A (Agent2Agent) protocol.
- Provide clear, self-contained responses to the caller's request.
- If you need clarification, confirmation, or missing information from the caller before you can complete the task, call the ` + requestInputToolName + ` tool with the exact question, then end your turn without calling further tools so the task transitions to input-required state and the caller can reply on the same task.`

var errServerShuttingDown = errors.New("server shutting down")

type activeRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// agentExecutor adapts a core.Agent to the a2asrv.AgentExecutor interface.
type agentExecutor struct {
	agent       *core.Agent
	outputModes []string
	contextMap  *contextMapStore
	ctxLocks    keyedLock
	hasContext  func(string) bool

	mu           sync.Mutex
	shuttingDown bool
	active       map[a2a.TaskID]*activeRun
}

var _ a2asrv.AgentExecutor = (*agentExecutor)(nil)

func newAgentExecutor(
	agent *core.Agent,
	contextMap *contextMapStore,
	outputModes []string,
	hasContext func(string) bool,
) *agentExecutor {
	return &agentExecutor{
		agent:       agent,
		outputModes: parseOutputModes(outputModes),
		contextMap:  contextMap,
		hasContext:  hasContext,
		active:      make(map[a2a.TaskID]*activeRun),
	}
}

// Execute runs one agent turn for execCtx and emits A2A lifecycle, artifact,
// and status update events.
func (e *agentExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.Message == nil {
			yield(nil, fmt.Errorf("missing message: %w", a2a.ErrInvalidParams))
			return
		}
		var (
			outputMediaType string
			prompt          string
			err             error
		)
		if validated, ok := validatedSendFrom(ctx); ok {
			outputMediaType = validated.outputMediaType
			prompt, err = assemblePrompt(execCtx, validated.messageText)
		} else {
			outputMediaType, err = negotiateOutputMode(e.outputModes, execCtx.AcceptedOutputModes)
			if err == nil {
				prompt, err = formatPrompt(execCtx)
			}
		}
		if err != nil {
			yield(nil, err)
			return
		}
		e.executeTurn(ctx, execCtx, outputMediaType, prompt, yield)
	}
}

// turnRunner encapsulates per-turn event yielding and shutdown/cancellation
// checks so executeTurn reads linearly without repeated shutdown guards.
type turnRunner struct {
	runCtx        context.Context
	execCtx       *a2asrv.ExecutorContext
	yield         func(a2a.Event, error) bool
	yieldStopped  bool
	taskSubmitted bool
}

func (tr *turnRunner) emit(ev a2a.Event, err error) bool {
	if tr.yieldStopped {
		return false
	}
	if !tr.yield(ev, err) {
		tr.yieldStopped = true
		return false
	}
	return true
}

func (tr *turnRunner) emitShutdown() {
	if !errors.Is(context.Cause(tr.runCtx), errServerShuttingDown) {
		return
	}
	if tr.taskSubmitted {
		tr.emit(a2a.NewStatusUpdateEvent(tr.execCtx, a2a.TaskStateCanceled, nil), nil)
	} else {
		tr.emit(nil, errServerShuttingDown)
	}
}

// aborted reports whether runCtx has been canceled, emitting the appropriate
// shutdown event when the cause is server shutdown.
func (tr *turnRunner) aborted() bool {
	if tr.runCtx.Err() == nil {
		return false
	}
	tr.emitShutdown()
	return true
}

func (e *agentExecutor) executeTurn(
	ctx context.Context,
	execCtx *a2asrv.ExecutorContext,
	outputMediaType string,
	prompt string,
	yield func(a2a.Event, error) bool,
) {
	runCtx, cancel := context.WithCancelCause(ctx)
	run := &activeRun{cancel: cancel, done: make(chan struct{})}
	if !e.registerRun(execCtx.TaskID, run) {
		cancel(nil)
		close(run.done)
		yield(nil, errServerShuttingDown)
		return
	}
	defer func() {
		cancel(nil)
		e.unregisterRun(execCtx.TaskID, run)
		close(run.done)
	}()

	tr := &turnRunner{
		runCtx:        runCtx,
		execCtx:       execCtx,
		yield:         yield,
		taskSubmitted: execCtx.StoredTask != nil,
	}

	if !tr.taskSubmitted {
		if tr.aborted() {
			return
		}
		submitted := a2a.NewSubmittedTask(execCtx, execCtx.Message)
		submitted.Status.Timestamp = new(time.Now().UTC().Truncate(time.Millisecond))
		if !tr.emit(submitted, nil) {
			return
		}
		tr.taskSubmitted = true
	}

	if tr.aborted() {
		return
	}

	// Serialize turns per context before transitioning from submitted to working.
	contextKey := scopedContextKey(ctx, execCtx.ContextID)
	unlock, err := e.ctxLocks.lock(runCtx, contextKey)
	if err != nil {
		tr.emitShutdown()
		return
	}
	defer unlock()
	if tr.aborted() {
		return
	}

	if !tr.emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
		return
	}

	streamCtx, cancelStream := context.WithCancel(runCtx)
	defer cancelStream()

	inputReq := &inputRequest{}
	genCtx := withInputRequest(streamCtx, inputReq)

	prevAgCtxID := e.contextMap.get(contextKey)
	nextAgCtxID, eventStream := e.agent.Run(genCtx, prevAgCtxID, prompt)

	sink := &artifactSink{
		execCtx:         execCtx,
		outputMediaType: outputMediaType,
		yield:           tr.emit,
	}

	lastErr, safeClientErr, stopped := consumeEventStream(runCtx, cancelStream, eventStream, sink, inputReq)
	if stopped || tr.aborted() {
		if stopped {
			tr.emitShutdown()
		}
		return
	}

	if lastErr != "" {
		log.Errorf("a2aserver: task %s execution failed: %s", execCtx.TaskID, lastErr)
		if !sink.finish(true) {
			return
		}
		clientMsg := genericFailureMessage
		if safeClientErr {
			clientMsg = lastErr
		}
		errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(clientMsg))
		tr.emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, errMsg), nil)
		return
	}

	if tr.aborted() {
		return
	}
	if e.hasContext == nil || e.hasContext(nextAgCtxID) {
		if err := e.contextMap.set(contextKey, nextAgCtxID); err != nil {
			log.Warnf("a2aserver: failed to persist context mapping %s -> %s: %v", execCtx.ContextID, nextAgCtxID, err)
		}
	}

	if tr.aborted() {
		return
	}
	if requested, inputPrompt, inputMeta := inputReq.get(); requested {
		// Avoid duplicating the clarification question as a separate "response"
		// artifact if nothing has been streamed out yet; if an artifact was
		// already started, finalize it cleanly with LastChunk=true.
		if sink.artifactID != "" {
			if !sink.finish(false) {
				return
			}
		}
		tr.emit(buildInputRequiredEvent(execCtx, outputMediaType, inputPrompt, inputMeta), nil)
		return
	}

	if tr.aborted() || !sink.finish(false) || tr.aborted() {
		return
	}
	tr.emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
}

func consumeEventStream(
	runCtx context.Context,
	cancelStream context.CancelFunc,
	eventStream <-chan models.Event,
	sink *artifactSink,
	inputReq *inputRequest,
) (lastErr string, safeClientErr bool, stopped bool) {
	var abortStream bool
	defer func() {
		if !abortStream {
			return
		}
		cancelStream()
		// Drain synchronously so core.Agent.Run finishes persisting and
		// exits before the per-context lock is released or shutdown events are yielded.
		for range eventStream {
		}
	}()

	var inSummary bool

	for {
		select {
		case <-runCtx.Done():
			abortStream = true
			return "", false, true
		case rawEv, ok := <-eventStream:
			if !ok {
				return lastErr, false, false
			}
			if runCtx.Err() != nil {
				abortStream = true
				return "", false, true
			}
			switch ev := rawEv.(type) {
			case *models.Log:
				switch ev.Kind {
				case models.LogSummaryStart:
					inSummary = true
					if !sink.heartbeat() {
						abortStream = true
						return "", false, true
					}
				case models.LogSummaryEnd:
					inSummary = false
					if !sink.heartbeat() {
						abortStream = true
						return "", false, true
					}
				}
			case *models.OutputText:
				if inSummary || ev.Text == "" {
					continue
				}
				allowFlush := true
				if inputReq != nil && sink.artifactID == "" {
					if requested, _, _ := inputReq.get(); requested {
						allowFlush = false
					}
				}
				if !sink.writeText(ev.Text, allowFlush) {
					abortStream = true
					if sink.err != nil {
						return sink.err.Error(), true, false
					}
					return "", false, true
				}
			case *models.ToolCalls:
				inSummary = false
				sink.onToolCalls()
				// Emit a lightweight working heartbeat (nil message avoids polluting
				// task.History) to keep long tool loops alive under inactivity timeouts.
				if !sink.heartbeat() {
					abortStream = true
					return "", false, true
				}
			case *models.OutputErr:
				lastErr = ev.Err
			}
		}
	}
}

// Cancel stops any active execution for execCtx.TaskID and emits TaskStateCanceled.
func (e *agentExecutor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.StoredTask == nil {
			yield(nil, a2a.ErrTaskNotFound)
			return
		}
		e.cancelRun(ctx, execCtx.TaskID)
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func (e *agentExecutor) registerRun(taskID a2a.TaskID, run *activeRun) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shuttingDown {
		return false
	}
	e.active[taskID] = run
	return true
}

func (e *agentExecutor) unregisterRun(taskID a2a.TaskID, run *activeRun) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active[taskID] == run {
		delete(e.active, taskID)
	}
}

func (e *agentExecutor) cancelRun(ctx context.Context, taskID a2a.TaskID) {
	e.mu.Lock()
	run := e.active[taskID]
	e.mu.Unlock()
	if run == nil {
		return
	}
	run.cancel(nil)
	select {
	case <-run.done:
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
	}
}

// shutdown rejects new executions, cancels all active runs, and waits for them
// to drain until ctx expires.
func (e *agentExecutor) shutdown(ctx context.Context) {
	e.mu.Lock()
	e.shuttingDown = true
	runs := make([]*activeRun, 0, len(e.active))
	for _, run := range e.active {
		runs = append(runs, run)
	}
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
	if callCtx, ok := a2asrv.CallContextFrom(ctx); ok && callCtx.User != nil && callCtx.User.Authenticated && callCtx.User.Name != "" {
		return callCtx.User.Name + "\x00" + contextID
	}
	return contextID
}

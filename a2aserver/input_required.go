package a2aserver

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"strings"
	"sync"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/tool"
)

const requestInputToolName = "a2a_request_input"

type requestInputInput struct {
	Prompt   string         `json:"prompt" jsonschema:"Clear question or instructions describing the additional input needed from the caller."`
	Metadata map[string]any `json:"metadata,omitempty" jsonschema:"Optional structured metadata to include with the input-required status update."`
}

type requestInputOutput struct {
	Requested bool   `json:"requested"`
	Message   string `json:"message"`
}

type inputRequestKey struct{}

type inputRequest struct {
	mu        sync.Mutex
	requested bool
	prompt    string
	metadata  map[string]any
}

func withInputRequest(ctx context.Context, req *inputRequest) context.Context {
	return context.WithValue(ctx, inputRequestKey{}, req)
}

func inputRequestFrom(ctx context.Context) (*inputRequest, bool) {
	req, ok := ctx.Value(inputRequestKey{}).(*inputRequest)
	return req, ok && req != nil
}

func (r *inputRequest) set(prompt string, metadata map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requested = true
	r.prompt = prompt
	if len(metadata) > 0 {
		r.metadata = maps.Clone(metadata)
	} else {
		r.metadata = nil
	}
}

func (r *inputRequest) isRequested() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requested
}

func (r *inputRequest) get() (bool, string, map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requested, r.prompt, maps.Clone(r.metadata)
}

// requestInputTool returns the built-in A2A server tool that lets the agent
// explicitly transition the active A2A task into TASK_STATE_INPUT_REQUIRED
// when additional user input or clarification is needed to continue.
func requestInputTool() *tool.Tool {
	return tool.NewJSONTool(
		requestInputToolName,
		"Request follow-up input from the A2A client and pause the current task in TASK_STATE_INPUT_REQUIRED state. "+
			"Use this when you cannot complete the request without clarification, confirmation, or missing information from the caller. "+
			"After calling this tool, stop calling additional tools and present the question clearly.",
		func(ctx context.Context, in *requestInputInput) (*requestInputOutput, error) {
			prompt := strings.TrimSpace(in.Prompt)
			if prompt == "" {
				return nil, errors.New("prompt is required")
			}
			req, ok := inputRequestFrom(ctx)
			if !ok {
				return &requestInputOutput{
					Requested: false,
					Message:   "not running inside an A2A task execution",
				}, nil
			}
			req.set(prompt, in.Metadata)
			return &requestInputOutput{
				Requested: true,
				Message:   "Input request recorded. Do not call more tools; conclude your response concisely with the question for the caller so the task transitions to input-required.",
			}, nil
		},
	)
}

func buildInputRequiredEvent(
	execCtx *a2asrv.ExecutorContext,
	outputMediaType string,
	inputPrompt string,
	inputMeta map[string]any,
) *a2a.TaskStatusUpdateEvent {
	var statusPart *a2a.Part
	if outputMediaType == jsonOutputMimeType {
		payload := map[string]any{"prompt": inputPrompt}
		if len(inputMeta) > 0 {
			payload["metadata"] = maps.Clone(inputMeta)
		}
		statusPart = &a2a.Part{
			Content:   a2a.Data{Value: payload},
			MediaType: jsonOutputMimeType,
		}
	} else {
		statusPart = &a2a.Part{
			Content:   a2a.Text(inputPrompt),
			MediaType: cmp.Or(outputMediaType, defaultOutputMimeType),
		}
	}
	msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, statusPart)
	statusEv := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, msg)
	if len(inputMeta) > 0 {
		msg.Metadata = maps.Clone(inputMeta)
		statusEv.Metadata = inputMeta
	}
	return statusEv
}

package a2aserver

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync/atomic"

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
			req, _ := ctx.Value(inputRequestKey{}).(*atomic.Pointer[requestInputInput])
			if req == nil {
				return &requestInputOutput{
					Requested: false,
					Message:   "not running inside an A2A task execution",
				}, nil
			}
			req.Store(&requestInputInput{Prompt: prompt, Metadata: in.Metadata})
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
	req *requestInputInput,
) *a2a.TaskStatusUpdateEvent {
	var statusPart *a2a.Part
	if outputMediaType == jsonOutputMimeType {
		payload := map[string]any{"prompt": req.Prompt}
		if len(req.Metadata) > 0 {
			payload["metadata"] = maps.Clone(req.Metadata)
		}
		statusPart = &a2a.Part{
			Content:   a2a.Data{Value: payload},
			MediaType: jsonOutputMimeType,
		}
	} else {
		statusPart = &a2a.Part{
			Content:   a2a.Text(req.Prompt),
			MediaType: outputMediaType,
		}
	}
	msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, statusPart)
	statusEv := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, msg)
	if len(req.Metadata) > 0 {
		msg.Metadata = maps.Clone(req.Metadata)
		statusEv.Metadata = maps.Clone(req.Metadata)
	}
	return statusEv
}

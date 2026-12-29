package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/skill"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
)

// TurnObserver optionally observes a subagent turn's streaming events
// (for example, to render indented terminal output in CLI mode).
type TurnObserver func() (onEvent func(models.Event), onDone func(ctxID string))

type agentInput struct {
	ContextId  string   `json:"context_id,omitempty" jsonschema:"Optional context ID to continue an existing conversation (for example, the context_id returned by a previous agent tool call). Omit to start a fresh subagent context."`
	ToolNames  []string `json:"tool_names,omitempty"`
	SkillPaths []string `json:"skill_paths,omitempty"`
	Prompt     string   `json:"prompt"`
}

type subagentConfig struct {
	allowedTools     map[string]*tool.Tool
	allowedSkills    *skill.Skills
	observer         TurnObserver
	restrictContexts bool
	allowNested      bool
}

func (r *Runtime) newAgentTool(cfg subagentConfig) *tool.Tool {
	return tool.NewJSONTool(
		models.AgentToolName,
		"Delegate task to a subagent that DOES NOT have context of the parent agent, and can only use the tools and skills provided. Optionally pass context_id to continue an existing conversation (for example, from a previous agent call).",
		func(ctx context.Context, in *agentInput) (*models.AgentOutput, error) {
			return r.runSubagent(ctx, in, cfg)
		},
	)
}

func (r *Runtime) runSubagent(ctx context.Context, in *agentInput, cfg subagentConfig) (*models.AgentOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	contextID := strings.TrimSpace(in.ContextId)
	priorMessages, err := r.loadSubagentHistory(ctx, contextID, cfg.restrictContexts)
	if err != nil {
		return nil, err
	}
	subAgent, err := r.newSubagent(in, cfg)
	if err != nil {
		return nil, err
	}

	var (
		persistedCtxID string
		output         subagentOutput
		onEvent        = output.add
	)
	if cfg.observer != nil {
		obsEvent, onDone := cfg.observer()
		if onDone != nil {
			defer func() { onDone(persistedCtxID) }()
		}
		if obsEvent != nil {
			onEvent = func(event models.Event) {
				obsEvent(event)
				output.add(event)
			}
		}
	}

	persistedCtxID = subAgent.runWithHistory(ctx, contextID, priorMessages, in.Prompt, onEvent)
	if parent := turnFromContext(ctx); parent != nil {
		parent.allowContext(persistedCtxID)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return output.result(persistedCtxID), nil
}

// newSubagent builds an Agent limited to the requested tools and skills, all of
// which cfg must allow.
func (r *Runtime) newSubagent(in *agentInput, cfg subagentConfig) (*Agent, error) {
	var delegateAgent bool
	subTools := make(map[string]*tool.Tool, len(in.ToolNames))
	for _, name := range in.ToolNames {
		if name == models.AgentToolName && cfg.allowNested {
			delegateAgent = true
			continue
		}
		subTool, ok := cfg.allowedTools[name]
		if !ok {
			return nil, fmt.Errorf("tool %s not found", name)
		}
		subTools[name] = subTool
	}

	subSkills, err := cfg.allowedSkills.Subset(in.SkillPaths)
	if err != nil {
		return nil, err
	}

	// Re-scope the agent tool when delegated so nested subagents cannot escalate
	// beyond their parent's allow-listed tools, skills, or conversation lineage.
	if delegateAgent {
		subTools[models.AgentToolName] = r.newAgentTool(subagentConfig{
			allowedTools:     maps.Clone(subTools),
			allowedSkills:    subSkills,
			observer:         cfg.observer,
			restrictContexts: true,
			allowNested:      true,
		})
	}

	instructions := slices.Concat(subSkills.BuildInstructions(), r.instructionsForTools(subTools))
	return r.buildAgent(subTools, instructions), nil
}

// subagentOutput collects a subagent's final response, last error and token
// usage (including that of nested subagents) from its events.
type subagentOutput struct {
	tokens   models.TokenUsage
	text     strings.Builder // text since the last tool call
	lastText string          // last non-blank text before a tool call
	lastErr  *models.OutputErr
}

func (o *subagentOutput) add(event models.Event) {
	switch e := event.(type) {
	case *models.OutputText:
		o.text.WriteString(e.Text)
	case *models.TokenUsage:
		o.tokens.Add(*e)
	case *models.OutputFnCall:
		o.endText()
	case *models.ToolCalls:
		o.endText()
		for subOut := range agentOutputs(e.Items) {
			o.tokens.Add(subOut.Tokens)
		}
	case *models.OutputErr:
		o.lastErr = e
	}
}

func (o *subagentOutput) endText() {
	o.lastText = cmp.Or(strings.TrimSpace(o.text.String()), o.lastText)
	o.text.Reset()
}

func (o *subagentOutput) result(contextID string) *models.AgentOutput {
	out := &models.AgentOutput{ContextId: contextID, Tokens: o.tokens}
	if o.lastErr != nil {
		out.Error = fmt.Sprintf("error generating response: %s", o.lastErr.Err)
	} else {
		out.LastResponseText = cmp.Or(strings.TrimSpace(o.text.String()), o.lastText)
	}
	return out
}

func (r *Runtime) loadSubagentHistory(ctx context.Context, contextId string, restrictContexts bool) ([]models.Message, error) {
	if contextId == "" {
		return nil, nil
	}
	if r.Store == nil {
		return nil, errors.New("context store is not configured")
	}
	// Check session/lineage scope before querying the store so
	// unauthorized callers cannot probe arbitrary context IDs.
	if restrictContexts && !turnFromContext(ctx).allowsContext(contextId) {
		return nil, fmt.Errorf("context %q not found or not accessible", contextId)
	}
	messages, err := r.Store.LoadContext(contextId)
	if errors.Is(err, store.ErrContextNotFound) {
		return nil, fmt.Errorf("context %q not found", contextId)
	}
	if err != nil {
		return nil, err
	}
	return messages, nil
}

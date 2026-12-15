package app

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/skill"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/a2a"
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

func (r *Runtime) newAgentTool(
	allowedTools map[string]*tool.Tool,
	allowedSkills *skill.Skills,
	observer TurnObserver,
	restrictContexts bool,
	allowNested bool,
) *tool.Tool {
	return tool.NewJSONTool(
		models.AgentToolName,
		"Delegate task to a subagent that DOES NOT have context of the parent agent, and can only use the tools and skills provided. Optionally pass context_id to continue an existing conversation (for example, from a previous agent call).",
		func(ctx context.Context, in *agentInput) (*models.AgentOutput, error) {
			return r.runSubagent(ctx, in, allowedTools, allowedSkills, observer, restrictContexts, allowNested)
		},
	)
}

func (r *Runtime) runSubagent(
	ctx context.Context,
	in *agentInput,
	allowedTools map[string]*tool.Tool,
	allowedSkills *skill.Skills,
	observer TurnObserver,
	restrictContexts bool,
	allowNested bool,
) (*models.AgentOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	contextID := strings.TrimSpace(in.ContextId)
	if err := r.validateSubagentContext(ctx, contextID, restrictContexts); err != nil {
		return nil, err
	}

	var delegateAgent bool
	subTools := make(map[string]*tool.Tool, len(in.ToolNames))
	for _, name := range in.ToolNames {
		if name == models.AgentToolName && allowNested {
			delegateAgent = true
			continue
		}
		subTool, ok := allowedTools[name]
		if !ok {
			return nil, fmt.Errorf("tool %s not found", name)
		}
		subTools[name] = subTool
	}

	subSkills, err := allowedSkills.Subset(in.SkillPaths)
	if err != nil {
		return nil, err
	}

	// Re-scope the agent tool when delegated so nested subagents cannot escalate
	// beyond their parent's allow-listed tools, skills, or conversation lineage.
	if delegateAgent {
		subTools[models.AgentToolName] = r.newAgentTool(maps.Clone(subTools), subSkills, observer, true, true)
	}

	instructions := subSkills.BuildInstructions()
	if slices.ContainsFunc(in.ToolNames, func(name string) bool { return strings.HasPrefix(name, a2a.ToolPrefix) }) {
		if s := r.a2aClients.BuildInstructions(); s != "" {
			instructions = append(instructions, s)
		}
	}

	var (
		obsEvent       func(models.Event)
		persistedCtxID string
		tokens         models.TokenUsage
		textBuf        strings.Builder
		lastText       string
		lastErr        *models.OutputErr
	)
	if observer != nil {
		var onDone func(string)
		obsEvent, onDone = observer()
		if onDone != nil {
			defer func() { onDone(persistedCtxID) }()
		}
	}

	subAgent := r.buildCoreAgent(subTools, instructions)
	persistedCtxID = subAgent.Run(ctx, contextID, in.Prompt, func(event models.Event) {
		if obsEvent != nil {
			obsEvent(event)
		}
		switch e := event.(type) {
		case *models.OutputText:
			textBuf.WriteString(e.Text)
		case *models.TokenUsage:
			tokens.Add(*e)
		case *models.ToolCalls:
			if textBuf.Len() > 0 {
				lastText = textBuf.String()
				textBuf.Reset()
			}
			lastErr = nil
			for _, tc := range e.Items {
				if tc.Name != models.AgentToolName {
					continue
				}
				var subOut models.AgentOutput
				if err := json.Unmarshal([]byte(tc.Result), &subOut); err == nil {
					tokens.Add(subOut.Tokens)
				}
			}
		case *models.OutputErr:
			lastErr = e
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	out := &models.AgentOutput{
		ContextId: persistedCtxID,
		Tokens:    tokens,
	}
	if lastErr != nil {
		out.Error = fmt.Sprintf("error generating response: %s", lastErr.Err)
	} else {
		out.LastResponseText = cmp.Or(textBuf.String(), lastText)
	}
	return out, nil
}

func (r *Runtime) validateSubagentContext(ctx context.Context, contextId string, restrictContexts bool) error {
	if contextId == "" {
		return nil
	}
	if r.Store == nil {
		return errors.New("context store is not configured")
	}
	// Check session/lineage scope before querying the store so
	// unauthorized callers cannot probe arbitrary context IDs.
	if restrictContexts && !core.IsTurnContextAllowed(ctx, contextId) {
		return fmt.Errorf("context %q not found or not accessible", contextId)
	}
	exists, err := r.Store.HasContext(contextId)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("context %q not found", contextId)
	}
	return nil
}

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

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/skill"
	"github.com/speed2exe/ag/store"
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
	if cfg.observer != nil {
		var onDone func(string)
		obsEvent, onDone = cfg.observer()
		if onDone != nil {
			defer func() { onDone(persistedCtxID) }()
		}
	}

	runner := newTurnRunner(r.buildAgent(subTools, instructions), func(event models.Event) {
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
	if contextID != "" {
		runner.initHistory(contextID, priorMessages)
	}
	persistedCtxID = runner.run(ctx, in.Prompt)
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

func (r *Runtime) loadSubagentHistory(ctx context.Context, contextId string, restrictContexts bool) ([]models.Message, error) {
	if contextId == "" {
		return nil, nil
	}
	if r.Store == nil {
		return nil, errors.New("context store is not configured")
	}
	// Check session/lineage scope before querying the store so
	// unauthorized callers cannot probe arbitrary context IDs.
	if restrictContexts && !isTurnContextAllowed(ctx, contextId) {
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

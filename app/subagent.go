package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/a2a"
	"github.com/speed2exe/ag/tool/builtin"
	"github.com/speed2exe/ag/tool/skill"
)

type preloadedContextStore struct {
	core.ContextStore
	preloadID  string
	preloadMsg []models.Message
}

func (s *preloadedContextStore) LoadContext(contextId string) ([]models.Message, error) {
	if contextId == s.preloadID {
		return s.preloadMsg, nil
	}
	return s.ContextStore.LoadContext(contextId)
}

func (r *Runtime) newAgentTool(
	allowedTools map[string]*tool.Tool,
	allowedSkills *skill.Skills,
	observer builtin.TurnObserver,
	restrictContexts bool,
) *tool.Tool {
	return builtin.Agent(func(ctx context.Context, contextId string, toolNames, skillPaths []string, prompt string) (*builtin.SubagentTurn, error) {
		preloaded, err := r.preloadSubagentContext(ctx, contextId, restrictContexts)
		if err != nil {
			return nil, err
		}

		subTools, hasA2a, err := selectSubagentTools(allowedTools, toolNames)
		if err != nil {
			return nil, err
		}

		subSkills, err := allowedSkills.Subset(skillPaths)
		if err != nil {
			return nil, err
		}

		// Re-scope the agent tool when delegated so nested subagents cannot
		// escalate beyond their parent's allow-listed tools, skills, or
		// conversation lineage.
		if _, ok := subTools[models.AgentToolName]; ok {
			subTools[models.AgentToolName] = r.newAgentTool(subTools, subSkills, observer, true)
		}

		instructions := subSkills.BuildInstructions()
		if hasA2a {
			if s := r.A2aClients.BuildInstructions(); s != "" {
				instructions = append(instructions, s)
			}
		}

		subAgent := r.buildCoreAgent(tool.SortedListFromMap(subTools), instructions)
		if r.Store != nil {
			if contextId != "" {
				subAgent.Store = &preloadedContextStore{
					ContextStore: r.Store,
					preloadID:    contextId,
					preloadMsg:   preloaded,
				}
			} else {
				subAgent.Store = r.Store
			}
		}
		stream, nextCtxID := subAgent.Run(ctx, contextId, prompt)
		return &builtin.SubagentTurn{
			Events:    stream,
			ContextId: nextCtxID,
		}, nil
	}, observer)
}

func (r *Runtime) preloadSubagentContext(ctx context.Context, contextId string, restrictContexts bool) ([]models.Message, error) {
	if contextId == "" {
		return nil, nil
	}
	if r.Store == nil {
		return nil, errors.New("context store is not configured")
	}
	// Check session/lineage scope before querying the store so
	// unauthorized callers cannot probe arbitrary context IDs.
	if restrictContexts && !core.IsTurnContextAllowed(ctx, contextId) {
		return nil, fmt.Errorf("context %q not found or not accessible", contextId)
	}
	msgs, err := r.Store.LoadContext(contextId)
	if err != nil {
		if errors.Is(err, store.ErrContextNotFound) {
			return nil, fmt.Errorf("context %q not found", contextId)
		}
		return nil, fmt.Errorf("failed to load context %q: %w", contextId, err)
	}
	return msgs, nil
}

func selectSubagentTools(allowedTools map[string]*tool.Tool, toolNames []string) (map[string]*tool.Tool, bool, error) {
	subTools := make(map[string]*tool.Tool, len(toolNames))
	hasA2a := false
	for _, name := range toolNames {
		subTool, ok := allowedTools[name]
		if !ok {
			return nil, false, fmt.Errorf("tool %s not found", name)
		}
		subTools[name] = subTool
		if strings.HasPrefix(name, a2a.ToolPrefix) {
			hasA2a = true
		}
	}
	return subTools, hasA2a, nil
}

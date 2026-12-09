package builtin

import (
	"context"
	"errors"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

type compactInput struct {
	Instructions string `json:"instructions,omitempty" jsonschema:"Optional guidance on what to prioritize or preserve when compacting the conversation history."`
}

type compactOutput struct {
	Compacted bool   `json:"compacted"`
	Message   string `json:"message"`
}

// Compact returns the built-in conversation compaction tool, which schedules
// on-demand history summarization via request.
func Compact(request func(ctx context.Context, instructions string) bool) *tool.Tool {
	return tool.NewJSONTool(
		models.CompactToolName,
		`Compact the conversation history into a summary to reduce context size. Use this when the context becomes long or noisy (e.g., after finishing a subtask or accumulating large tool outputs), or when the user asks to compact the conversation.`,
		func(ctx context.Context, input *compactInput) (*compactOutput, error) {
			if request == nil || !request(ctx, input.Instructions) {
				return nil, errors.New("no active conversation to compact")
			}
			return &compactOutput{
				Compacted: true,
				Message:   "Conversation compaction scheduled; history will be compacted before the next turn.",
			}, nil
		},
	)
}

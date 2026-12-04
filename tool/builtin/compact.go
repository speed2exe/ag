package builtin

import (
	"context"
	"errors"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// CompactRequester schedules on-demand conversation compaction for the active
// turn bound to ctx, returning false if no active turn can be compacted.
type CompactRequester func(ctx context.Context, instructions string) bool

// Compact returns the built-in conversation compaction tool, which schedules
// on-demand history summarization via request.
func Compact(request CompactRequester) *tool.Tool {
	return tool.NewJSONTool(
		models.CompactToolName,
		`Compact the conversation history into a summary to reduce context size. Use this when the context becomes long or noisy (e.g., after finishing a subtask or accumulating large tool outputs), or when the user asks to compact the conversation.`,
		func(ctx context.Context, input *models.CompactInput) (*models.CompactOutput, error) {
			if request == nil || !request(ctx, input.Instructions) {
				return nil, errors.New("no active conversation to compact")
			}
			return &models.CompactOutput{
				Compacted: true,
				Message:   "Conversation compaction scheduled; history will be compacted before the next turn.",
			}, nil
		},
	)
}

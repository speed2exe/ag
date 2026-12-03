package consts

import _ "embed"

// SummarizerBeforeLastUserPrompt is sent after the full history (with active
// system instructions and tools to preserve prompt caching); its output replaces
// that entire history and is placed, as a user-role message, before the next
// user prompt.
//
//go:embed prompts/before_user_prompt.md
var SummarizerBeforeLastUserPrompt string

// SummarizerAfterLastUserPrompt is sent after the full history (with active
// system instructions and tools to preserve prompt caching); its output
// replaces messages after the last user prompt so the agent can continue the
// in-progress task.
//
//go:embed prompts/after_user_prompt.md
var SummarizerAfterLastUserPrompt string

// SummarizerCompact is sent when the model calls the compact tool to compress
// the full conversation history into a clean handoff summary.
//
//go:embed prompts/compact.md
var SummarizerCompact string

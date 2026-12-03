package core

import _ "embed"

//go:embed prompts/before_user_prompt.md
var promptBeforeLastUserPrompt string

//go:embed prompts/after_user_prompt.md
var promptAfterLastUserPrompt string

//go:embed prompts/compact.md
var promptCompact string

package models

// Event is a sealed interface implemented by all items emitted on streaming
// event channels from LLM providers and core.Agent.Run.
type Event interface{ isEvent() }

// OutputText is an incremental chunk of assistant response text.
type OutputText struct {
	Text string
}

func (*OutputText) isEvent() {}

// OutputReasoning is an incremental chunk of model reasoning/thinking text.
type OutputReasoning struct {
	Reasoning string
}

func (*OutputReasoning) isEvent() {}

// OutputFnCall announces the start of a tool call with its call ID and name.
type OutputFnCall struct {
	CallId string
	Name   string
}

func (*OutputFnCall) isEvent() {}

// OutputFnArgs is an incremental JSON argument chunk for the active tool call.
type OutputFnArgs struct {
	Args string
}

func (*OutputFnArgs) isEvent() {}

// OutputErr reports an error from the LLM stream or runtime. It also implements
// Message so stream errors are preserved in conversation history.
type OutputErr struct {
	Err string `json:"Err"`
}

func (*OutputErr) isEvent()   {}
func (*OutputErr) isMessage() {}

// TokenUsage reports token consumption for a single model generation call.
type TokenUsage struct {
	InputTokens           int `json:"total_input_tokens"`
	InputTokensCached     int `json:"total_input_tokens_cached"`
	OutputTokens          int `json:"total_output_tokens"`
	OutputTokensReasoning int `json:"total_output_tokens_reasoning"`
}

func (*TokenUsage) isEvent() {}

// IsZero reports whether all token counts in u are zero.
func (u TokenUsage) IsZero() bool {
	return u == (TokenUsage{})
}

// Add accumulates other into u.
func (u *TokenUsage) Add(other TokenUsage) {
	u.InputTokens += other.InputTokens
	u.InputTokensCached += other.InputTokensCached
	u.OutputTokens += other.OutputTokens
	u.OutputTokensReasoning += other.OutputTokensReasoning
}

// LogKind categorizes a Log lifecycle event so consumers (such as terminal
// renderers and A2A servers) can handle warnings and summarization boundaries
// without parsing English text.
type LogKind int

const (
	LogInfo LogKind = iota
	LogWarn
	LogSummaryStart
	LogSummaryEnd
)

// Log carries a status, warning, or progress message (e.g. summarization start/finish).
type Log struct {
	Text string
	Kind LogKind
}

func (*Log) isEvent() {}

// Spin instructs terminal renderers to show an elapsed-time spinner while
// waiting for model or tool activity.
type Spin struct{}

func (*Spin) isEvent() {}

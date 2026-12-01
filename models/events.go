package models

// Event is a sealed interface implemented by all items emitted on streaming
// event channels from LLM providers and core.GenerateStream.
type Event interface{ isEvent() }

// Output is a sealed subset of Event representing incremental output produced
// by an LLM turn (text, reasoning, function calls/arguments, or errors).
type Output interface{ isOutput() }

// OutputText is an incremental chunk of assistant response text.
type OutputText struct{ Text string }

func (*OutputText) isOutput() {}
func (*OutputText) isEvent()  {}

// OutputReasoning is an incremental chunk of model reasoning/thinking text.
type OutputReasoning struct{ Reasoning string }

func (*OutputReasoning) isOutput() {}
func (*OutputReasoning) isEvent()  {}

// OutputFnCall announces the start of a tool call with its call ID and name.
type OutputFnCall struct{ CallId, Name string }

func (*OutputFnCall) isOutput() {}
func (*OutputFnCall) isEvent()  {}

// OutputFnArgs is an incremental JSON argument chunk for the active tool call.
type OutputFnArgs struct{ Args string }

func (*OutputFnArgs) isOutput() {}
func (*OutputFnArgs) isEvent()  {}

// OutputErr reports an error from the LLM stream or runtime. It also implements
// Message so stream errors are preserved in conversation history.
type OutputErr struct{ Err string }

func (*OutputErr) isOutput()  {}
func (*OutputErr) isEvent()   {}
func (*OutputErr) isMessage() {}

// TokenUsage reports token consumption for a single model generation call.
type TokenUsage struct {
	InputTokens           int
	InputTokensCached     int
	OutputTokens          int
	OutputTokensReasoning int
}

func (*TokenUsage) isEvent() {}

// Log carries a status or progress message (e.g. summarization start/finish).
type Log struct{ Text string }

func (*Log) isEvent() {}

// Spin instructs terminal renderers to show an elapsed-time spinner while
// waiting for model or tool activity.
type Spin struct{}

func (*Spin) isEvent() {}

// Compacted notifies listeners (such as core's contextRecorder) that the active
// conversation history was replaced by Messages after compaction.
type Compacted struct{ Messages []Message }

func (*Compacted) isEvent() {}

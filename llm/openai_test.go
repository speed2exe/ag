package llm

import (
	"strings"
	"testing"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/speed2exe/ag/models"
)

func newOpenAITestClient(baseURL string) *openaiClient {
	return &openaiClient{
		client: openai.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(baseURL)),
		model:  "gpt-5",
	}
}

func runOpenAIStream(t *testing.T, instructions []string, sse []string, prompt string) []models.Event {
	t.Helper()
	srv, _ := serveSSEData(t, sse)
	return collectStream(t, newOpenAITestClient(srv.URL), instructions, &models.UserPrompt{Text: prompt})
}

func TestToResponsesInputSanitizesMalformedArgs(t *testing.T) {
	input := toResponsesInput([]models.Message{
		&models.UserPrompt{Text: "hi"},
		&models.ToolCalls{Items: []*models.ToolCall{
			{CallId: "c1", Name: "bash", Args: "   {invalid", Result: "err"},
			{CallId: "c2", Name: "bash", Args: `{"command":"ls"}`, Result: "ok"},
		}},
	})
	if len(input) != 5 {
		t.Fatalf("len(input) = %d, want 5", len(input))
	}
	if input[1].OfFunctionCall == nil || input[1].OfFunctionCall.Arguments != "{}" {
		t.Fatalf("expected sanitized {}, got %+v", input[1].OfFunctionCall)
	}
	if input[2].OfFunctionCall == nil || input[2].OfFunctionCall.Arguments != `{"command":"ls"}` {
		t.Fatalf("expected preserved args, got %+v", input[2].OfFunctionCall)
	}
}

func TestGenerateStreamValidationAndSyncPanics(t *testing.T) {
	srv, hits := serveSSEData(t, nil)
	assertEmptyInputError(t, newOpenAITestClient(srv.URL), hits, &models.UserPrompt{Text: ""})
}

func TestOpenAIGenerateStreamSSE(t *testing.T) {
	tests := []struct {
		name         string
		instructions []string
		prompt       string
		sse          []string
		want         []models.Event
	}{
		{
			name:         "interleaved parallel function calls",
			instructions: []string{"sys"},
			prompt:       "run both",
			sse: []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":""}}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"lua","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":1,"delta":"{\"code\":"}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"cmd\":\"ls\"}"}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":1,"delta":"\"1+1\"}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc_2","output_index":1,"arguments":"{\"code\":\"1+1\"}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"cmd\":\"ls\"}"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"cmd\":\"ls\"}"}}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"lua","arguments":"{\"code\":\"1+1\"}"}}`,
				`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":20},"output_tokens":40,"output_tokens_details":{"reasoning_tokens":5}}}}`,
			},
			want: []models.Event{
				&models.OutputFnCall{CallId: "call_1", Name: "bash"},
				&models.OutputFnArgs{Args: `{"cmd":"ls"}`},
				&models.OutputFnCall{CallId: "call_2", Name: "lua"},
				&models.OutputFnArgs{Args: `{"code":"1+1"}`},
				&models.TokenUsage{InputTokens: 100, InputTokensCached: 20, OutputTokens: 40, OutputTokensReasoning: 5},
			},
		},
		{
			name:   "added without item id reconciles with done",
			prompt: "pwd",
			sse: []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"bash","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"cmd\":\"pwd\"}"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"cmd\":\"pwd\"}"}}`,
				`{"type":"response.completed","response":{"id":"resp_1"}}`,
			},
			want: []models.Event{
				&models.OutputFnCall{CallId: "call_1", Name: "bash"},
				&models.OutputFnArgs{Args: `{"cmd":"pwd"}`},
			},
		},
		{
			name:   "orphan delta buffered and backfilled on done",
			prompt: "hi",
			sse: []string{
				`{"type":"response.function_call_arguments.delta","item_id":"fc_orphan","output_index":0,"delta":"{\"cmd\":"}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_orphan","output_index":0,"delta":"\"echo hi\"}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc_orphan","output_index":0,"arguments":"{\"cmd\":\"echo hi\"}"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_orphan","type":"function_call","call_id":"call_orphan","name":"bash","arguments":"{\"cmd\":\"echo hi\"}"}}`,
				`{"type":"response.completed","response":{"id":"resp_1"}}`,
			},
			want: []models.Event{
				&models.OutputFnCall{CallId: "call_orphan", Name: "bash"},
				&models.OutputFnArgs{Args: `{"cmd":"echo hi"}`},
			},
		},
		{
			name:   "zero usage not emitted",
			prompt: "hi",
			sse: []string{
				`{"type":"response.output_text.delta","delta":"hello"}`,
				`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":0,"output_tokens":0}}}`,
			},
			want: []models.Event{
				&models.OutputText{Text: "hello"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertEvents(t, runOpenAIStream(t, tc.instructions, tc.sse, tc.prompt), tc.want...)
		})
	}
}

func TestGenerateStreamTruncatedIncompleteAndFailed(t *testing.T) {
	tests := []struct {
		name       string
		sse        []string
		wantPrefix []models.Event
		wantErr    string
	}{
		{
			name:       "truncated stream",
			sse:        []string{`{"type":"response.output_text.delta","delta":"partial"}`},
			wantPrefix: []models.Event{&models.OutputText{Text: "partial"}},
			wantErr:    "truncated",
		},
		{
			name:    "response.incomplete without usage",
			sse:     []string{`{"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"max_output_tokens"}}}`},
			wantErr: "max_output_tokens",
		},
		{
			name:       "response.incomplete with usage",
			sse:        []string{`{"type":"response.incomplete","response":{"id":"resp_1","incomplete_details":{"reason":"content_filter"},"usage":{"input_tokens":15,"output_tokens":5}}}`},
			wantPrefix: []models.Event{&models.TokenUsage{InputTokens: 15, OutputTokens: 5}},
			wantErr:    "content_filter",
		},
		{
			name:       "response.failed",
			sse:        []string{`{"type":"response.failed","response":{"id":"resp_1","error":{"code":"server_error","message":"backend down"},"usage":{"input_tokens":10,"output_tokens":0}}}`},
			wantPrefix: []models.Event{&models.TokenUsage{InputTokens: 10}},
			wantErr:    "backend down",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			evs := runOpenAIStream(t, nil, tc.sse, "hi")
			if len(evs) != len(tc.wantPrefix)+1 {
				t.Fatalf("got %d events (%#v), want %d", len(evs), evs, len(tc.wantPrefix)+1)
			}
			assertEvents(t, evs[:len(tc.wantPrefix)], tc.wantPrefix...)
			if errEv, ok := evs[len(evs)-1].(*models.OutputErr); !ok || !strings.Contains(errEv.Err, tc.wantErr) {
				t.Fatalf("last event = %#v, want OutputErr containing %q", evs[len(evs)-1], tc.wantErr)
			}
		})
	}
}

func TestOpenAISkipsEmptyMessages(t *testing.T) {
	if items := toResponsesInput([]models.Message{
		&models.UserPrompt{Text: ""},
		&models.AgentResponse{Text: ""},
		&models.OutputErr{Err: ""},
	}); len(items) != 0 {
		t.Fatalf("expected 0 input items for empty messages, got %d", len(items))
	}
}

func TestOpenAIRefusalDeltaAndDone(t *testing.T) {
	t.Run("uses accumulated refusal deltas when refusal.done is absent", func(t *testing.T) {
		evs := runOpenAIStream(t, nil, []string{
			`{"type":"response.refusal.delta","delta":"I cannot "}`,
			`{"type":"response.refusal.delta","delta":"do that."}`,
			`{"type":"response.completed","response":{"id":"resp_1"}}`,
		}, "hi")
		assertEvents(t, evs, &models.OutputErr{Err: "response refused: I cannot do that."})
	})

	t.Run("empty subsequent refusal.done does not overwrite prior refusal", func(t *testing.T) {
		evs := runOpenAIStream(t, nil, []string{
			`{"type":"response.refusal.done","refusal":"Refused."}`,
			`{"type":"response.refusal.done","refusal":""}`,
			`{"type":"response.completed","response":{"id":"resp_1"}}`,
		}, "hi")
		assertEvents(t, evs, &models.OutputErr{Err: "response refused: Refused."})
	})
}

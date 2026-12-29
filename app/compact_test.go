package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// textOfTokens returns text that estimateTokens sizes at n tokens.
func textOfTokens(n int) string { return strings.Repeat("x", n*charsPerToken) }

func toolStep(id string, tokens int) *models.ToolCalls {
	return &models.ToolCalls{Items: []*models.ToolCall{{CallId: id, Name: "noop", Args: "{}", Result: textOfTokens(tokens)}}}
}

func callEvents(id, name string, inputTokens int) []models.Event {
	return []models.Event{
		&models.OutputFnCall{CallId: id, Name: name},
		&models.TokenUsage{InputTokens: inputTokens},
	}
}

// describe renders messages compactly for shape comparisons.
func describe(messages []models.Message) string {
	var parts []string
	for _, msg := range messages {
		switch m := msg.(type) {
		case *models.UserPrompt:
			parts = append(parts, "user:"+m.Text[:min(len(m.Text), 8)])
		case *models.AgentResponse:
			parts = append(parts, "agent:"+m.Text[:min(len(m.Text), 8)])
		case *models.Summary:
			parts = append(parts, "summary")
		case *models.ToolCalls:
			ids := make([]string, len(m.Items))
			for i, tc := range m.Items {
				ids[i] = tc.CallId
			}
			parts = append(parts, "tools:"+strings.Join(ids, "+"))
		default:
			parts = append(parts, fmt.Sprintf("%T", msg))
		}
	}
	return strings.Join(parts, " ")
}

func TestCompactionKeepsRecentSteps(t *testing.T) {
	work := []models.Message{
		&models.UserPrompt{Text: "task"},
		toolStep("a", 9000),
		&models.AgentResponse{Text: "next"},
		toolStep("b", 1000),
		toolStep("c", 1000),
	}
	small := []models.Message{&models.UserPrompt{Text: "old"}, &models.AgentResponse{Text: "reply"}}
	large := []models.Message{&models.UserPrompt{Text: "old"}, &models.AgentResponse{Text: textOfTokens(6000)}}

	for _, tc := range []struct {
		name       string
		earlier    []models.Message
		requested  bool
		want       string
		wantPrompt string
	}{
		{"forced keeps small earlier turns", small, false, "user:old agent:reply user:task agent:next tools:b tools:c summary", promptAfterLastUserPrompt},
		{"forced folds large earlier turns", large, false, "user:task agent:next tools:b tools:c summary", promptCompact},
		{"requested folds earlier turns", small, true, "user:task agent:next tools:b tools:c summary", promptCompact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := newFakeModel(&models.OutputText{Text: "# S"})
			r := newRunner(&Agent{Model: model, MaxContextTokens: 20_000}, slices.Concat(tc.earlier, work)...)
			r.step, r.contextTokens, r.compactRequested = 3, 20_000, tc.requested
			if !r.maybeCompactMessages(t.Context()) {
				t.Fatal("maybeCompactMessages returned false")
			}
			if got := describe(r.messages); got != tc.want {
				t.Fatalf("messages = %s\nwant       %s", got, tc.want)
			}
			sent := model.calls[0].messages
			if got := sent[len(sent)-1].(*models.UserPrompt).Text; got != tc.wantPrompt {
				t.Fatalf("wrong summary prompt: %.60q", got)
			}
		})
	}
}

func TestRecentSteps(t *testing.T) {
	for _, tc := range []struct {
		name     string
		messages []models.Message
		want     string
	}{
		{"empty", nil, ""},
		{"no trailing tool calls", []models.Message{toolStep("a", 100), &models.AgentResponse{Text: "x"}}, ""},
		{"last step too large", []models.Message{toolStep("a", 100), toolStep("b", 900)}, ""},
		{"does not split a step", []models.Message{toolStep("a", 900), &models.AgentResponse{Text: textOfTokens(300)}, toolStep("b", 10)}, ""},
		{"stops at an earlier summary", []models.Message{toolStep("a", 900), &models.Summary{Text: "s"}, toolStep("b", 10)}, "tools:b"},
		{"capped", []models.Message{toolStep("a", 200_000), toolStep("b", 9000), toolStep("c", 9000)}, "tools:c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := describe(recentSteps(tc.messages)); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestContextLimitTriggersOnceUntilGrowth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary models.Event
	}{
		{"summary succeeds but context stays large", &models.OutputText{Text: "# S"}},
		{"summary fails", &models.OutputErr{Err: "boom"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &fakeModel{callEvents: [][]models.Event{
				callEvents("1", "noop", 700),
				callEvents("2", "noop", 800), // reaches the limit
				{tc.summary},
				callEvents("3", "noop", 850), // new base
				callEvents("4", "noop", 940), // grew by less than limit/8
				callEvents("5", "noop", 960),
				{tc.summary},
				{&models.OutputText{Text: "done"}},
			}}
			a := &Agent{Model: model, Tools: []*tool.Tool{noopTool("noop")}, MaxContextTokens: 800}
			a.Run(t.Context(), "", "work", nil)

			var summaries []int
			for i, call := range model.calls {
				if call.opts.DisableCacheWrites {
					summaries = append(summaries, i)
				}
			}
			if !slices.Equal(summaries, []int{2, 6}) || len(model.calls) != 8 {
				t.Fatalf("summary calls at %v of %d, want [2 6] of 8", summaries, len(model.calls))
			}
		})
	}
}

func TestContextLimitCountsToolOutputAndMissingUsage(t *testing.T) {
	big := noopTool("big")
	big.Call = func(ctx context.Context, _ []byte) ([]byte, error) { return []byte(textOfTokens(900)), nil }
	for _, usage := range []models.Event{&models.TokenUsage{InputTokens: 100}, &models.TokenUsage{}} {
		model := &fakeModel{callEvents: [][]models.Event{
			{&models.OutputFnCall{CallId: "1", Name: "big"}, usage},
			{&models.OutputText{Text: "# S"}},
			{&models.OutputText{Text: "done"}},
		}}
		a := &Agent{Model: model, Tools: []*tool.Tool{big}, MaxContextTokens: 900}
		a.Run(t.Context(), "", "work", nil)
		if len(model.calls) != 3 || !model.calls[1].opts.DisableCacheWrites {
			t.Fatalf("usage=%+v: got %d calls, want a summary as call 2 of 3", usage, len(model.calls))
		}
	}
}

func TestContextLimitBeforeUserPrompt(t *testing.T) {
	history := []models.Message{&models.UserPrompt{Text: "old"}, &models.AgentResponse{Text: textOfTokens(1000)}}
	for _, tc := range []struct {
		name  string
		first models.Event
		want  string
	}{
		{"summarizes", &models.OutputText{Text: "# S"}, "summary agent:xxxxxxxx user:new"},
		{"keeps history on failure", &models.OutputErr{Err: "boom"}, "user:old agent:xxxxxxxx user:new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memStore{contexts: map[string][]models.Message{"ctx": history}}
			model := &fakeModel{callEvents: [][]models.Event{{tc.first}, {&models.OutputText{Text: "done"}}}}
			a := &Agent{Model: model, Store: store, MaxContextTokens: 1000, MaxMessagesBeforeUserPrompt: 64}
			a.Run(t.Context(), "ctx", "new", nil)
			if len(model.calls) != 2 {
				t.Fatalf("got %d calls, want 2", len(model.calls))
			}
			if got := describe(model.calls[1].messages); got != tc.want {
				t.Fatalf("messages = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestCompactToolReportsOutcome(t *testing.T) {
	bigPrompt := textOfTokens(minCompactTokens)
	for _, tc := range []struct {
		name, prompt string
		summary      models.Event // nil when no summarization is expected
		want         string
	}{
		{"skipped when small", "hi", nil, `"status":"skipped"`},
		{"failed", bigPrompt, &models.OutputErr{Err: "boom"}, `"status":"failed"`},
		{"compacted", bigPrompt, &models.OutputText{Text: "# S"}, `"status":"compacted"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &fakeModel{callEvents: [][]models.Event{
				{&models.OutputFnCall{CallId: "1", Name: "big"}},
				{&models.OutputFnCall{CallId: "2", Name: compactToolName}},
			}}
			if tc.summary != nil {
				model.callEvents = append(model.callEvents, []models.Event{tc.summary})
			}
			model.callEvents = append(model.callEvents, []models.Event{&models.OutputText{Text: "done"}})
			big := noopTool("big")
			big.Call = func(context.Context, []byte) ([]byte, error) { return []byte(textOfTokens(1000)), nil }

			var emitted *models.ToolCalls
			a := &Agent{Model: model, Tools: []*tool.Tool{big, compactTool()}}
			a.Run(t.Context(), "", tc.prompt, func(ev models.Event) {
				if tcs, ok := ev.(*models.ToolCalls); ok {
					emitted = tcs
				}
			})
			if len(model.calls) != len(model.callEvents) {
				t.Fatalf("got %d calls, want %d", len(model.calls), len(model.callEvents))
			}
			msgs := model.calls[len(model.calls)-1].messages
			if tc.want == `"status":"compacted"` {
				msgs = msgs[:len(msgs)-1] // the summary
			}
			last, ok := msgs[len(msgs)-1].(*models.ToolCalls)
			if !ok || !strings.Contains(last.Items[0].Result, tc.want) {
				t.Fatalf("last message = %s, want compact result with %s", describe(msgs), tc.want)
			}
			if tc.summary != nil && !strings.Contains(emitted.Items[0].Result, "scheduled") {
				t.Fatalf("emitted tool call was mutated: %s", emitted.Items[0].Result)
			}
		})
	}
}

func TestCompactReminder(t *testing.T) {
	run := func(tools []*tool.Tool, limit int) (*fakeModel, []models.Message) {
		store := &memStore{}
		model := &fakeModel{callEvents: [][]models.Event{
			callEvents("1", "noop", 79_000),
			callEvents("2", "noop", 81_000),
			{&models.OutputText{Text: "done"}},
		}}
		a := &Agent{Model: model, Store: store, Tools: tools, CompactReminderTokens: limit, MaxStepsAfterUserPrompt: 128}
		return model, store.contexts[a.Run(t.Context(), "", "work", nil)]
	}
	withCompact := []*tool.Tool{noopTool("noop"), compactTool()}

	model, saved := run(withCompact, 80_000)
	for i, want := range []bool{false, false, true} {
		got := model.calls[i].opts.EphemeralSuffix
		if strings.Contains(got, "Context: 81k tokens") != want || strings.Contains(got, "Context:") != want {
			t.Fatalf("call %d suffix = %q, want reminder=%v", i, got, want)
		}
	}
	if got := describe(saved); got != "user:work tools:1 tools:2 agent:done" {
		t.Fatalf("saved = %s, want no reminder persisted", got)
	}

	for name, m := range map[string]*fakeModel{
		"disabled":        func() *fakeModel { m, _ := run(withCompact, 0); return m }(),
		"no compact tool": func() *fakeModel { m, _ := run(withCompact[:1], 80_000); return m }(),
	} {
		if got := m.calls[2].opts.EphemeralSuffix; strings.Contains(got, "Context:") {
			t.Fatalf("%s: suffix = %q, want no compact reminder", name, got)
		}
	}
}

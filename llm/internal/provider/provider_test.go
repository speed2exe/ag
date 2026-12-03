package provider

import (
	"context"
	"errors"
	"testing"

	"github.com/speed2exe/ag/models"
)

func TestEmitSkipsWhenContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ch := make(chan models.Event, 4)
	for range 20 {
		if Emit(ctx, ch, &models.OutputText{Text: "x"}) {
			t.Fatal("Emit returned true on already-canceled context")
		}
	}
	if len(ch) != 0 {
		t.Fatalf("expected 0 events emitted, got %d", len(ch))
	}
}

func TestStreamEmitsErrorOnlyWhenActive(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ch := Stream(ctx, func(_ func(models.Event) bool) error {
		return errors.New("boom")
	})
	for ev := range ch {
		t.Fatalf("unexpected event on canceled stream: %T", ev)
	}

	ch2 := Stream(t.Context(), func(_ func(models.Event) bool) error {
		return errors.New("boom")
	})
	var gotErr *models.OutputErr
	for ev := range ch2 {
		if e, ok := ev.(*models.OutputErr); ok {
			gotErr = e
		}
	}
	if gotErr == nil || gotErr.Err != "boom" {
		t.Fatalf("got OutputErr=%v, want boom", gotErr)
	}
}

package main

import (
	"testing"

	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
)

func TestResolveInitialContextId(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.SaveSession("work", "ctx-work"); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	tests := []struct {
		name       string
		closeStore bool
		settings   setting.Settings
		want       string
	}{
		{"explicit context id without session", false, setting.Settings{ContextId: "ctx-explicit"}, "ctx-explicit"},
		{"matching session returns stored context id", false, setting.Settings{SessionKey: "work"}, "ctx-work"},
		{"missing session returns empty", false, setting.Settings{SessionKey: "missing"}, ""},
		{"store error falls back to explicit context id", true, setting.Settings{SessionKey: "work", ContextId: "ctx-fallback"}, "ctx-fallback"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.closeStore {
				_ = st.Close()
			}
			if got := resolveInitialContextId(st, &tc.settings); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

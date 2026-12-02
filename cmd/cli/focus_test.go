package main

import "testing"

func TestFocusParser(t *testing.T) {
	tests := []struct {
		name   string
		chunks [][]byte
		want   bool
	}{
		{
			name:   "initial state is focused",
			chunks: nil,
			want:   true,
		},
		{
			name:   "focus out",
			chunks: [][]byte{[]byte("\033[O")},
			want:   false,
		},
		{
			name:   "focus out then focus in",
			chunks: [][]byte{[]byte("\033[O"), []byte("\033[I")},
			want:   true,
		},
		{
			name:   "focus out split across reads",
			chunks: [][]byte{[]byte("\033"), []byte("["), []byte("O")},
			want:   false,
		},
		{
			name:   "repeated ESC before CSI O",
			chunks: [][]byte{[]byte("\033\033[O")},
			want:   false,
		},
		{
			name:   "CSI ESC followed by CSI O",
			chunks: [][]byte{[]byte("\033[\033[O")},
			want:   false,
		},
		{
			name:   "interleaved keystrokes and other CSI sequences ignored",
			chunks: [][]byte{[]byte("hello\033[A\033[1;5O\033[Oworld\033[1;5I")},
			want:   false,
		},
		{
			name:   "multiple events in single read",
			chunks: [][]byte{[]byte("\033[O\033[I\033[O")},
			want:   false,
		},
		{
			name:   "nil tracker Stop returns true",
			chunks: nil,
			want:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := newFocusParser()
			for _, chunk := range tc.chunks {
				p.feed(chunk)
			}
			if p.focused != tc.want {
				t.Fatalf("focused = %v, want %v", p.focused, tc.want)
			}
		})
	}

	var nilTracker *focusTracker
	if !nilTracker.Stop() {
		t.Fatal("(*focusTracker)(nil).Stop() = false, want true")
	}
}

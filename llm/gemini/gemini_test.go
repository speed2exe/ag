package gemini

import (
	"fmt"
	"testing"

	"google.golang.org/genai/interactions/models/interactions"
)

func TestThoughtCacheRingBufferEviction(t *testing.T) {
	var c thoughtCache
	step := []interactions.Step{interactions.NewStep(interactions.ThoughtStep{Signature: new("sig")})}

	for i := range maxCachedThoughts + 5 {
		c.put(fmt.Sprintf("call-%d", i), step)
	}
	// Updating an existing key must not evict another entry.
	c.put(fmt.Sprintf("call-%d", maxCachedThoughts+4), step)

	for i := range 5 {
		if _, ok := c.get(fmt.Sprintf("call-%d", i)); ok {
			t.Fatalf("expected call-%d to be evicted", i)
		}
	}
	for i := 5; i < maxCachedThoughts+5; i++ {
		if _, ok := c.get(fmt.Sprintf("call-%d", i)); !ok {
			t.Fatalf("expected call-%d to remain cached", i)
		}
	}
}

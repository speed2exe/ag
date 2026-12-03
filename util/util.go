// Package util provides small, zero-dependency generic helpers for pointers
// and channel streams.
package util

// OptPtr returns a pointer to v if v is non-zero, otherwise nil.
func OptPtr[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

// StreamActions drains eventStream and invokes each action in order for every
// item received.
func StreamActions[T any](eventStream <-chan T, actions ...func(T)) {
	for event := range eventStream {
		for _, action := range actions {
			action(event)
		}
	}
}

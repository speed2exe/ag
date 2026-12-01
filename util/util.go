// Package util provides small, zero-dependency generic helpers for pointers
// and channel pipelines.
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

// FeedChan tees every item from src into both dest and the returned channel.
// It returns a channel that closes once src is exhausted (or if dest is closed).
func FeedChan[T any](src <-chan T, dest chan<- T) <-chan T {
	ret := make(chan T, cap(src))
	go func() {
		defer close(ret)
		defer func() {
			if recover() != nil {
				// dest was closed; stop forwarding
			}
		}()
		for v := range src {
			dest <- v
			ret <- v
		}
	}()
	return ret
}

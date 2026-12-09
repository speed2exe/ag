package a2aserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/push"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/speed2exe/ag/store"
)

func taskStoreAuthenticator(requireAuth bool) taskstore.Authenticator {
	return func(ctx context.Context) (string, error) {
		if user := authenticatedUser(ctx); user != "" {
			return user, nil
		}
		if requireAuth {
			return "", a2a.ErrUnauthenticated
		}
		return "anonymous", nil
	}
}

// validatedPushConfigStore wraps push.InMemoryPushConfigStore with strict
// http/https URL validation.
type validatedPushConfigStore struct {
	*push.InMemoryPushConfigStore
}

func newPushConfigStore() *validatedPushConfigStore {
	return &validatedPushConfigStore{InMemoryPushConfigStore: push.NewInMemoryStore()}
}

func (s *validatedPushConfigStore) Save(ctx context.Context, taskID a2a.TaskID, config *a2a.PushConfig) (*a2a.PushConfig, error) {
	if err := validatePushConfig(config); err != nil {
		return nil, fmt.Errorf("%w: %w", a2a.ErrInvalidParams, err)
	}
	return s.InMemoryPushConfigStore.Save(ctx, taskID, config)
}

func validatePushConfig(cfg *a2a.PushConfig) error {
	if cfg == nil {
		return errors.New("push config cannot be nil")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid push config endpoint URL %q: must be an http or https URL with a host", cfg.URL)
	}
	return nil
}

// contextStore maps A2A context IDs to ag store.Store context IDs using the
// shared SQLite sessions table.
type contextStore struct {
	store *store.Store
}

func (s *contextStore) get(contextID string) string {
	if s == nil || s.store == nil {
		return ""
	}
	id, err := s.store.GetSession("a2a:" + contextID)
	if err != nil {
		slog.Warn("a2aserver: failed to load context mapping", "contextID", contextID, "err", err)
		return ""
	}
	return id
}

func (s *contextStore) set(contextID, agCtxID string) error {
	if s == nil || s.store == nil {
		return nil
	}
	return s.store.SaveSession("a2a:"+contextID, agCtxID)
}

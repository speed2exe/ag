package a2aserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
)

const (
	defaultAPIKeyHeader  = "X-API-Key"
	schemeNameBearerAuth = a2a.SecuritySchemeName("bearerAuth")
	schemeNameAPIKeyAuth = a2a.SecuritySchemeName("apiKeyAuth")
)

// authConfig configures and enforces optional Bearer token and/or API key
// authentication across all A2A transports (JSON-RPC, HTTP+JSON REST, and gRPC)
// and populates CallContext.User on success.
type authConfig struct {
	a2asrv.PassthroughCallInterceptor
	hasBearer    bool
	bearerDigest [sha256.Size]byte
	hasAPIKey    bool
	apiKeyDigest [sha256.Size]byte
	apiKeyHeader string
}

func newAuthConfig(bearerToken, apiKey, apiKeyHeader string) authConfig {
	cfg := authConfig{
		apiKeyHeader: cmp.Or(strings.TrimSpace(apiKeyHeader), defaultAPIKeyHeader),
	}
	if tok := strings.TrimSpace(bearerToken); tok != "" {
		cfg.hasBearer = true
		cfg.bearerDigest = sha256.Sum256([]byte(tok))
	}
	if key := strings.TrimSpace(apiKey); key != "" {
		cfg.hasAPIKey = true
		cfg.apiKeyDigest = sha256.Sum256([]byte(key))
	}
	return cfg
}

func (c authConfig) enabled() bool {
	return c.hasBearer || c.hasAPIKey
}

// security returns the A2A SecuritySchemes and SecurityRequirementsOptions
// matching c. When both Bearer token and API key are configured, either
// satisfies the requirement.
func (c authConfig) security() (a2a.NamedSecuritySchemes, a2a.SecurityRequirementsOptions) {
	if !c.enabled() {
		return nil, nil
	}
	schemes := make(a2a.NamedSecuritySchemes)
	var reqs a2a.SecurityRequirementsOptions
	if c.hasBearer {
		schemes[schemeNameBearerAuth] = a2a.HTTPAuthSecurityScheme{
			Scheme:      "bearer",
			Description: "HTTP Bearer token authentication via the Authorization header.",
		}
		reqs = append(reqs, a2a.SecurityRequirements{schemeNameBearerAuth: a2a.SecuritySchemeScopes{}})
	}
	if c.hasAPIKey {
		schemes[schemeNameAPIKeyAuth] = a2a.APIKeySecurityScheme{
			Location:    a2a.APIKeySecuritySchemeLocationHeader,
			Name:        c.apiKeyHeader,
			Description: "API key authentication via HTTP header or gRPC metadata.",
		}
		reqs = append(reqs, a2a.SecurityRequirements{schemeNameAPIKeyAuth: a2a.SecuritySchemeScopes{}})
	}
	return schemes, reqs
}

// Before implements a2asrv.CallInterceptor.
func (c authConfig) Before(ctx context.Context, callCtx *a2asrv.CallContext, _ *a2asrv.Request) (context.Context, any, error) {
	if callCtx == nil {
		return ctx, nil, a2a.ErrUnauthenticated
	}
	params := callCtx.ServiceParams()
	if c.hasBearer {
		vals, _ := params.Get("authorization")
		if slices.ContainsFunc(vals, func(raw string) bool {
			scheme, rest, ok := strings.Cut(strings.TrimSpace(raw), " ")
			return ok && strings.EqualFold(scheme, "Bearer") && matchesDigest(strings.TrimSpace(rest), c.bearerDigest)
		}) {
			callCtx.User = a2asrv.NewAuthenticatedUser("bearer", nil)
			return ctx, nil, nil
		}
	}
	if c.hasAPIKey {
		vals, _ := params.Get(c.apiKeyHeader)
		if slices.ContainsFunc(vals, func(raw string) bool {
			return matchesDigest(strings.TrimSpace(raw), c.apiKeyDigest)
		}) {
			callCtx.User = a2asrv.NewAuthenticatedUser("apikey", nil)
			return ctx, nil, nil
		}
	}
	return ctx, nil, a2a.ErrUnauthenticated
}

func matchesDigest(candidate string, want [sha256.Size]byte) bool {
	sum := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(sum[:], want[:]) == 1
}

// authenticatedUser returns the authenticated caller's username from ctx, or
// "" if the request is unauthenticated.
func authenticatedUser(ctx context.Context) string {
	if callCtx, ok := a2asrv.CallContextFrom(ctx); ok && callCtx.User != nil && callCtx.User.Authenticated && callCtx.User.Name != "" {
		return callCtx.User.Name
	}
	return ""
}

func (c authConfig) taskStoreAuthenticator() taskstore.Authenticator {
	requireAuth := c.enabled()
	return func(ctx context.Context) (string, error) {
		if user := authenticatedUser(ctx); user != "" {
			return user, nil
		}
		if requireAuth {
			return "", a2a.ErrUnauthenticated
		}
		// taskstore.InMemory.List rejects empty usernames as unauthenticated.
		return "anonymous", nil
	}
}

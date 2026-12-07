package a2aserver

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	defaultAPIKeyHeader  = "X-API-Key"
	schemeNameBearerAuth = a2a.SecuritySchemeName("bearerAuth")
	schemeNameAPIKeyAuth = a2a.SecuritySchemeName("apiKeyAuth")
	authUserNameBearer   = "bearer"
	authUserNameAPIKey   = "apikey"
)

// authConfig configures optional authentication for the A2A server.
type authConfig struct {
	bearerToken  string
	apiKey       string
	apiKeyHeader string
}

func (c authConfig) enabled() bool {
	return c.bearerToken != "" || c.apiKey != ""
}

func (c authConfig) securitySchemes() a2a.NamedSecuritySchemes {
	if !c.enabled() {
		return nil
	}
	schemes := make(a2a.NamedSecuritySchemes)
	if c.bearerToken != "" {
		schemes[schemeNameBearerAuth] = a2a.HTTPAuthSecurityScheme{
			Scheme:      "bearer",
			Description: "HTTP Bearer token authentication via the Authorization header.",
		}
	}
	if c.apiKey != "" {
		schemes[schemeNameAPIKeyAuth] = a2a.APIKeySecurityScheme{
			Location:    a2a.APIKeySecuritySchemeLocationHeader,
			Name:        c.apiKeyHeader,
			Description: "API key authentication via HTTP header or gRPC metadata.",
		}
	}
	return schemes
}

// securityRequirements returns the A2A SecurityRequirementsOptions matching c.
// When both Bearer token and API key are configured, either satisfies the requirement.
func (c authConfig) securityRequirements() a2a.SecurityRequirementsOptions {
	var reqs a2a.SecurityRequirementsOptions
	if c.bearerToken != "" {
		reqs = append(reqs, a2a.SecurityRequirements{
			schemeNameBearerAuth: a2a.SecuritySchemeScopes{},
		})
	}
	if c.apiKey != "" {
		reqs = append(reqs, a2a.SecurityRequirements{
			schemeNameAPIKeyAuth: a2a.SecuritySchemeScopes{},
		})
	}
	return reqs
}

// authInterceptor enforces configured Bearer token and/or API key authentication
// across all A2A transports (JSON-RPC, HTTP+JSON REST, and gRPC) and populates
// CallContext.User on success.
type authInterceptor struct {
	a2asrv.PassthroughCallInterceptor
	cfg authConfig
}

// Before implements a2asrv.CallInterceptor.
func (a *authInterceptor) Before(ctx context.Context, callCtx *a2asrv.CallContext, _ *a2asrv.Request) (context.Context, any, error) {
	if callCtx == nil || callCtx.ServiceParams() == nil {
		return ctx, nil, a2a.ErrUnauthenticated
	}
	userName, scheme, ok := a.authenticate(callCtx.ServiceParams())
	if !ok {
		return ctx, nil, a2a.ErrUnauthenticated
	}
	callCtx.User = a2asrv.NewAuthenticatedUser(userName, map[string]any{
		"scheme": string(scheme),
	})
	return ctx, nil, nil
}

func (a *authInterceptor) authenticate(params *a2asrv.ServiceParams) (string, a2a.SecuritySchemeName, bool) {
	if a.cfg.bearerToken != "" {
		vals, _ := params.Get("authorization")
		for _, raw := range vals {
			if token, ok := parseBearerToken(raw); ok && constantTimeEqual(token, a.cfg.bearerToken) {
				return authUserNameBearer, schemeNameBearerAuth, true
			}
		}
	}
	if a.cfg.apiKey != "" {
		vals, _ := params.Get(a.cfg.apiKeyHeader)
		for _, raw := range vals {
			if constantTimeEqual(strings.TrimSpace(raw), a.cfg.apiKey) {
				return authUserNameAPIKey, schemeNameAPIKeyAuth, true
			}
		}
	}
	return "", "", false
}

func parseBearerToken(headerVal string) (string, bool) {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(headerVal), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(rest)
	return token, token != ""
}

func constantTimeEqual(a, b string) bool {
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// authenticatedUser returns the authenticated caller's username from ctx, or
// "" if the request is unauthenticated.
func authenticatedUser(ctx context.Context) string {
	if callCtx, ok := a2asrv.CallContextFrom(ctx); ok && callCtx.User != nil && callCtx.User.Authenticated && callCtx.User.Name != "" {
		return callCtx.User.Name
	}
	return ""
}

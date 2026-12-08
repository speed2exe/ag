package a2a

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2acompat/a2av0"
	a2agrpcv0 "github.com/a2aproject/a2a-go/v2/a2agrpc/v0"
	a2agrpcv1 "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

func newHTTPClient() *http.Client {
	// Use ResponseHeaderTimeout instead of http.Client.Timeout so long-lived
	// streaming responses (SendStreamingMessage / SubscribeToTask) are bounded
	// by context cancellation rather than cut off after a fixed wall-clock duration.
	httpClient := &http.Client{
		CheckRedirect: safeRedirectPolicy,
	}
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport := dt.Clone()
		transport.ResponseHeaderTimeout = 3 * time.Minute
		httpClient.Transport = transport
	}
	return httpClient
}

func newClientFactory(httpClient *http.Client) *a2aclient.Factory {
	return a2aclient.NewFactory(
		a2aclient.WithConfig(a2aclient.Config{
			PreferredTransports: []a2acore.TransportProtocol{
				a2acore.TransportProtocolJSONRPC,
				a2acore.TransportProtocolHTTPJSON,
				a2acore.TransportProtocolGRPC,
			},
		}),
		a2aclient.WithJSONRPCTransport(httpClient),
		a2aclient.WithRESTTransport(httpClient),
		a2av0.WithJSONRPCTransport(a2av0.JSONRPCTransportConfig{Client: httpClient}),
		a2av0.WithRESTTransport(a2av0.RESTTransportConfig{Client: httpClient}),
		a2aclient.WithTransport(a2acore.TransportProtocolGRPC, grpcTransportFactory(a2agrpcv1.NewGRPCTransport)),
		a2aclient.WithCompatTransport(a2av0.Version, a2acore.TransportProtocolGRPC, grpcTransportFactory(a2agrpcv0.NewGRPCTransport)),
	)
}

// safeRedirectPolicy restricts HTTP redirects to at most 10 hops on the same
// hostname and rejects non-HTTP(S) schemes and HTTPS-to-HTTP downgrades.
func safeRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("disallowed redirect with nil URL")
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
	}
	if len(via) > 0 && via[0].URL != nil {
		orig := via[0].URL
		prev := via[len(via)-1].URL
		if prev != nil && strings.EqualFold(prev.Scheme, "https") && scheme != "https" {
			return fmt.Errorf("disallowed redirect scheme downgrade to %q", req.URL.Scheme)
		}
		if !strings.EqualFold(req.URL.Hostname(), orig.Hostname()) {
			return fmt.Errorf("disallowed cross-host redirect from %q to %q", orig.Hostname(), req.URL.Hostname())
		}
	}
	return nil
}

func grpcTransportFactory(newTransport func(*grpc.ClientConn) a2aclient.Transport) a2aclient.TransportFactory {
	return a2aclient.TransportFactoryFn(func(ctx context.Context, card *a2acore.AgentCard, iface *a2acore.AgentInterface) (a2aclient.Transport, error) {
		_, target, useTLS, ok := parseInterfaceEndpoint(iface.URL, a2acore.TransportProtocolGRPC)
		if !ok {
			target, useTLS = iface.URL, true
		}
		creds := insecure.NewCredentials()
		if useTLS {
			creds = credentials.NewTLS(&tls.Config{})
		}
		conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(creds))
		if err != nil {
			return nil, err
		}
		return newTransport(conn), nil
	})
}

// filterSafeInterfaces drops remote-advertised interface URLs that use
// disallowed schemes or redirect traffic to a different hostname than rawURL
// (preventing SSRF via untrusted AgentCards while permitting multi-port
// HTTP/gRPC endpoints on the same host).
func filterSafeInterfaces(rawURL string, card *a2acore.AgentCard) error {
	baseURL, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid configured agent URL %q", rawURL)
	}
	baseScheme := baseURL.Scheme
	isFileCard := baseScheme == "file"
	baseHost := baseURL.Hostname()
	if !isFileCard && baseHost == "" {
		return fmt.Errorf("invalid configured agent URL %q", rawURL)
	}
	requireTLS := baseScheme == "https"
	valid := make([]*a2acore.AgentInterface, 0, len(card.SupportedInterfaces))
	for _, iface := range card.SupportedInterfaces {
		if iface == nil || iface.URL == "" {
			continue
		}
		host, _, useTLS, ok := parseInterfaceEndpoint(iface.URL, iface.ProtocolBinding)
		if !ok || (requireTLS && !useTLS) {
			continue
		}
		if !isFileCard && !strings.EqualFold(host, baseHost) {
			continue
		}
		valid = append(valid, iface)
	}
	if len(valid) == 0 {
		return fmt.Errorf("no supported interfaces match configured host %q", baseHost)
	}
	card.SupportedInterfaces = valid
	return nil
}

func parseInterfaceEndpoint(rawURL string, protocol a2acore.TransportProtocol) (host, grpcTarget string, useTLS, ok bool) {
	if !strings.Contains(rawURL, "://") && protocol == a2acore.TransportProtocolGRPC {
		h, port, err := net.SplitHostPort(rawURL)
		if err != nil || !isValidSchemelessGRPCHost(h) || !isValidPort(port) {
			return "", "", false, false
		}
		return h, rawURL, !isLoopbackHost(h), true
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return "", "", false, false
	}
	switch u.Scheme {
	case "https":
		return u.Hostname(), net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "443")), true, true
	case "http":
		return u.Hostname(), net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "80")), false, true
	case "grpcs":
		if protocol != a2acore.TransportProtocolGRPC {
			return "", "", false, false
		}
		return u.Hostname(), net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "443")), true, true
	case "grpc":
		if protocol != a2acore.TransportProtocolGRPC {
			return "", "", false, false
		}
		return u.Hostname(), net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "80")), false, true
	default:
		return "", "", false, false
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isValidSchemelessGRPCHost(host string) bool {
	return host != "" && !strings.ContainsFunc(host, func(r rune) bool {
		return r == '/' || unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func isValidPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n >= 1
}

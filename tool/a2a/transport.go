package a2a

import (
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

func newClientFactory() (*a2aclient.Factory, *http.Transport) {
	// Use ResponseHeaderTimeout instead of http.Client.Timeout so long-lived
	// streaming responses (SendStreamingMessage / SubscribeToTask) are bounded
	// by context cancellation rather than cut off after a fixed wall-clock duration.
	var (
		rt        http.RoundTripper
		transport *http.Transport
	)
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
		transport.ResponseHeaderTimeout = 3 * time.Minute
		rt = transport
	}
	httpClient := &http.Client{
		Transport:     rt,
		CheckRedirect: safeRedirectPolicy,
	}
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
	), transport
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
		if (strings.EqualFold(orig.Scheme, "https") || (prev != nil && strings.EqualFold(prev.Scheme, "https"))) && scheme != "https" {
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
		target, creds := parseGRPCTarget(iface.URL)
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
	baseScheme := strings.ToLower(baseURL.Scheme)
	isFileCard := baseScheme == "file"
	baseHost := baseURL.Hostname()
	if !isFileCard && baseHost == "" {
		return fmt.Errorf("invalid configured agent URL %q", rawURL)
	}
	requireTLS := baseScheme == "https" || baseScheme == "grpcs"
	valid := make([]*a2acore.AgentInterface, 0, len(card.SupportedInterfaces))
	for _, iface := range card.SupportedInterfaces {
		if iface == nil || iface.URL == "" {
			continue
		}
		host, ok := validateInterfaceHost(iface, requireTLS)
		if !ok {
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

func validateInterfaceHost(iface *a2acore.AgentInterface, requireTLS bool) (string, bool) {
	if !strings.Contains(iface.URL, "://") && iface.ProtocolBinding == a2acore.TransportProtocolGRPC {
		host, port, err := net.SplitHostPort(iface.URL)
		if err != nil || !isValidSchemelessGRPCHost(host) || !isValidPort(port) {
			return "", false
		}
		if requireTLS && isLoopbackHost(host) {
			return "", false
		}
		return host, true
	}
	u, err := url.Parse(iface.URL)
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if requireTLS {
			return "", false
		}
	case "grpcs":
		if iface.ProtocolBinding != a2acore.TransportProtocolGRPC {
			return "", false
		}
	case "grpc":
		if requireTLS || iface.ProtocolBinding != a2acore.TransportProtocolGRPC {
			return "", false
		}
	default:
		return "", false
	}
	return u.Hostname(), true
}

func parseGRPCTarget(rawURL string) (string, credentials.TransportCredentials) {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		host := u.Host
		switch strings.ToLower(u.Scheme) {
		case "http", "grpc":
			if u.Port() == "" {
				host = net.JoinHostPort(u.Hostname(), "80")
			}
			return host, insecure.NewCredentials()
		case "https", "grpcs":
			if u.Port() == "" {
				host = net.JoinHostPort(u.Hostname(), "443")
			}
			return host, credentials.NewTLS(&tls.Config{})
		}
	}
	host, _, err := net.SplitHostPort(rawURL)
	if err != nil {
		host = rawURL
	}
	if isLoopbackHost(host) {
		return rawURL, insecure.NewCredentials()
	}
	return rawURL, credentials.NewTLS(&tls.Config{})
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isValidSchemelessGRPCHost(host string) bool {
	if host == "" {
		return false
	}
	for _, r := range host {
		if r == '/' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func isValidPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n >= 1
}

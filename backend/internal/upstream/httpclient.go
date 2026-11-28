package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"mcp-foyer/internal/config"
)

// httpClientFor builds the HTTP client used to reach one streamable HTTP
// server.
//
// Both of the settings this handles — custom headers and an outbound
// proxy — end up here rather than on the transport because the MCP SDK's
// streamable client takes an *http.Client and nothing else. Everything
// that has to vary per server therefore has to be expressed as part of
// that client.
func httpClientFor(cfg config.MCPServer) (*http.Client, error) {
	// Cloning the default rather than building a fresh http.Transport
	// keeps the standard connection pooling and, importantly, the
	// standard proxy behaviour: with no proxy configured here, the usual
	// HTTP_PROXY/HTTPS_PROXY/NO_PROXY variables still apply. An explicit
	// proxy in the configuration overrides them for this server alone.
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("the default HTTP transport is %T, not *http.Transport",
			http.DefaultTransport)
	}
	transport = transport.Clone()

	if cfg.Proxy != "" {
		proxy, err := url.Parse(cfg.Proxy)
		if err != nil {
			return nil, fmt.Errorf("parse proxy %q: %w", cfg.Proxy, err)
		}
		transport.Proxy = http.ProxyURL(proxy)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = config.DefaultMCPServer().Timeout
	}

	// Deliberately no Client.Timeout. It bounds the whole exchange
	// including reading the body, and the streamable HTTP transport keeps
	// a long-lived GET open to receive server-initiated messages — a
	// client timeout would sever that stream on a fixed schedule and make
	// list-changed notifications stop arriving. Per-request deadlines
	// come from the context at each call site, which is where the
	// server's configured timeout is applied.
	client := &http.Client{Transport: &upstreamTransport{Transport: transport, headers: cfg.Headers, deleteTimeout: timeout}}
	if len(cfg.Headers) != 0 || cfg.OAuth != nil {
		client.CheckRedirect = sameOriginRedirect
	}
	return client, nil
}

func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	first := via[0].URL
	if req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		return http.ErrUseLastResponse
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

type upstreamTransport struct {
	*http.Transport
	headers       map[string]string
	deleteTimeout time.Duration
}

func (t *upstreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if len(t.headers) > 0 {
		req = req.Clone(req.Context())
		for name, value := range t.headers {
			req.Header.Set(name, value)
		}
	}
	if req.Method != http.MethodDelete {
		return t.Transport.RoundTrip(req)
	}
	// The SDK deletes a session with its lifetime context, which it
	// cancels only after DELETE finishes. Bound that final exchange so
	// an unavailable upstream cannot hold reconfiguration or shutdown.
	ctx, cancel := context.WithTimeout(req.Context(), t.deleteTimeout)
	resp, err := t.Transport.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &sessionDeleteBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type sessionDeleteBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *sessionDeleteBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

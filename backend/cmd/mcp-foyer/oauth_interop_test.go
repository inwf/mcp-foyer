package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"mcp-foyer/internal/access"
	"mcp-foyer/internal/config"
	"mcp-foyer/internal/testmcp"
)

var oauthProviderDir = flag.String("oauth-provider-dir", "", "directory containing the oidc-provider dependency for OAuth interoperability tests")

func TestTwoAgentsShareOneUpstreamLoginAcrossTokenRotationAndGatewayRestart(t *testing.T) {
	if *oauthProviderDir == "" {
		t.Skip("set -oauth-provider-dir to a directory with oidc-provider@9 installed")
	}
	for _, registration := range []string{"dynamic", "preregistered", "tool-triggered", "proactive"} {
		t.Run(registration, func(t *testing.T) {
			dir := isolated(t)
			admin, agents := rand.Text(), []string{rand.Text(), rand.Text()}
			credentials := filepath.Join(dir, "access.json")
			body, err := json.Marshal(map[string]any{"adminPassword": admin, "agents": map[string]string{"editor": agents[0], "terminal": agents[1]}})
			if err != nil {
				t.Fatal(err)
			}
			if err := config.WritePrivateFile(credentials, body); err != nil {
				t.Fatal(err)
			}
			t.Setenv(access.FileEnv, credentials)
			launch := func() (string, func()) {
				addr, stop := commandServing(t, "serve", "--data-dir", dir, "--port", "0")
				stop = sync.OnceFunc(stop)
				t.Cleanup(stop)
				return "http://" + addr, stop
			}
			base, stop := launch()
			mux := http.NewServeMux()
			protected := httptest.NewUnstartedServer(mux)
			resource := "http://" + protected.Listener.Addr().String() + "/mcp"
			issuer := startIdentityProvider(t, resource, base+"/api/oauth/callback")
			issuers := []string{issuer}
			if registration == "preregistered" {
				// The registration belongs to the second advertised issuer.
				issuers = []string{startIdentityProvider(t, resource, base+"/api/oauth/callback"), issuer}
			}
			toolsOnly := registration == "tool-triggered" || registration == "proactive"
			latest := protectEchoServer(mux, issuer, resource, issuers, toolsOnly)
			protected.Start()
			t.Cleanup(func() { stop(); protected.Close() })

			oauth := map[string]string{}
			if registration == "preregistered" {
				oauth = map[string]string{"issuer": issuer, "clientId": "registered", "clientSecret": "registered-password"}
			}
			entry, err := json.Marshal(map[string]any{"name": "notes", "server": map[string]any{
				"transport": "streamable-http", "url": resource, "oauth": oauth, "exposedTools": []string{"echo", "sleep"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			sendAdminRequest(t, http.DefaultClient, http.MethodPost, base, "/api/servers", admin, string(entry), http.StatusCreated).Body.Close()
			if toolsOnly {
				waitForAuthorizedServer(t, base, admin)
			}
			if registration == "tool-triggered" {
				echoThroughAgent(t, base, agents[0], "editor", false)
			}
			if registration == "dynamic" {
				cancelBrowserSignIn(t, base, admin)
			}
			clientID := authorizeInBrowser(t, base, issuer, admin)
			echoThroughAgent(t, base, agents[0], "editor", true)
			first := latest.Load()
			echoThroughAgent(t, base, agents[1], "terminal", true)
			if first == nil || latest.Load() != first {
				t.Fatal("the two agents did not share the upstream access token")
			}
			if registration == "tool-triggered" {
				callThroughAgent(t, base, agents[1], "terminal", "notes_sleep", map[string]int{"seconds": 0}, "slept", false)
				if authorizeInBrowser(t, base, issuer, admin) != clientID {
					t.Fatal("requesting additional scopes registered a new OAuth client")
				}
				callThroughAgent(t, base, agents[1], "terminal", "notes_sleep", map[string]int{"seconds": 0}, "slept", true)
				echoThroughAgent(t, base, agents[0], "editor", true)
			}
			if registration == "dynamic" {
				// The provider sets a 14-second lifetime. oauth2 refreshes
				// within ten seconds of expiry, before the access token expires.
				time.Sleep(5 * time.Second)
				echoThroughAgent(t, base, agents[0], "editor", true)
				rotated := latest.Load()
				if rotated == first {
					t.Fatal("the first access token was not refreshed")
				}
				stop()
				base, _ = launch()
				waitForAuthorizedServer(t, base, admin)
				time.Sleep(5 * time.Second)
				echoThroughAgent(t, base, agents[1], "terminal", true)
				if latest.Load() == rotated {
					t.Fatal("the restarted gateway did not refresh the account again")
				}
			}
			sendAdminRequest(t, http.DefaultClient, http.MethodDelete, base, "/api/servers/notes/oauth", admin, "", http.StatusNoContent).Body.Close()
			echoThroughAgent(t, base, agents[0], "editor", false)
		})
	}
}

func startIdentityProvider(t *testing.T, resource, redirect string) string {
	t.Helper()
	dir, err := filepath.Abs(*oauthProviderDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, "node", "testdata/oauth-provider.mjs", dir, resource, redirect)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- strings.TrimSpace(line)
	}()
	select {
	case issuer := <-ready:
		if !strings.HasPrefix(issuer, "http://127.0.0.1:") {
			t.Fatalf("authorization server did not report its address: %q", issuer)
		}
		return issuer
	case <-time.After(15 * time.Second):
		t.Fatal("authorization server did not start")
		return ""
	}
}

func protectEchoServer(mux *http.ServeMux, issuer, resource string, issuers []string, toolsOnly bool) *atomic.Value {
	latest := new(atomic.Value)
	metadata := "/.well-known/oauth-protected-resource/mcp"
	mux.Handle(metadata, auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: resource, AuthorizationServers: issuers, ScopesSupported: []string{"tools"},
	}))
	verify := func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		form := url.Values{"token": {token}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, issuer+"/token/introspection", strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		req.SetBasicAuth("resource", "resource-password")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("token introspection returned HTTP %d", resp.StatusCode)
		}
		var info struct {
			Active   bool   `json:"active"`
			Audience string `json:"aud"`
			Scope    string `json:"scope"`
			Subject  string `json:"sub"`
			Expiry   int64  `json:"exp"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
			return nil, err
		}
		if !info.Active || info.Audience != resource || info.Subject != "owner" {
			return nil, auth.ErrInvalidToken
		}
		latest.Store(token)
		return &auth.TokenInfo{UserID: info.Subject, Scopes: strings.Fields(info.Scope), Expiration: time.Unix(info.Expiry, 0)}, nil
	}
	public := testmcp.Handler(testmcp.ModeFull)
	protected := func(scope string) http.Handler {
		return auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
			Scopes: []string{scope}, ResourceMetadataURL: strings.TrimSuffix(resource, "/mcp") + metadata,
		})(public)
	}
	if toolsOnly {
		echo, sleep := protected("tools"), protected("extra")
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				public.ServeHTTP(w, r)
				return
			}
			body, err := io.ReadAll(r.Body)
			r.Body.Close()
			var request struct {
				Method string
				Params struct{ Name string }
			}
			if err != nil || json.Unmarshal(body, &request) != nil {
				http.Error(w, "invalid MCP request", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			switch {
			case request.Method != "tools/call":
				public.ServeHTTP(w, r)
			case request.Params.Name == "sleep":
				sleep.ServeHTTP(w, r)
			default:
				echo.ServeHTTP(w, r)
			}
		})
	} else {
		mux.Handle("/mcp", protected("tools"))
	}
	return latest
}

func sendAdminRequest(t *testing.T, client *http.Client, method, base, path, password, body string, want int) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(access.AdminUser, password)
	req.Header.Set("Origin", base)
	req.Header.Set("Content-Type", "application/json")
	local := *client
	local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := local.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != want {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		t.Fatalf("%s %s returned HTTP %d: %s", method, req.URL.Path, resp.StatusCode, msg)
	}
	return resp
}

func waitForAuthorizedServer(t *testing.T, base, admin string) {
	t.Helper()
	var server serverRow
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp := sendAdminRequest(t, http.DefaultClient, http.MethodGet, base, "/api/servers/notes", admin, "", http.StatusOK)
		err := json.NewDecoder(resp.Body).Decode(&server)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if server.Status.State == "connected" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("upstream status after restarting: %s (%s)", server.Status.State, server.Status.Error)
}

func startBrowserSignIn(t *testing.T, client *http.Client, base, admin string) string {
	t.Helper()
	start := sendAdminRequest(t, client, http.MethodPost, base, "/api/servers/notes/oauth/login", admin, "", http.StatusOK)
	defer start.Body.Close()
	var link struct{ URL string }
	if err := json.NewDecoder(start.Body).Decode(&link); err != nil {
		t.Fatal(err)
	}
	return link.URL
}

func cancelBrowserSignIn(t *testing.T, base, admin string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: jar, Timeout: 15 * time.Second}
	cancelURL := func() string {
		t.Helper()
		consent, err := url.Parse(startBrowserSignIn(t, browser, base, admin))
		if err != nil || consent.Query().Get("state") == "" {
			t.Fatal("the sign-in URL needs OAuth state")
		}
		query := url.Values{"state": {consent.Query().Get("state")}, "error": {"access_denied"}}
		return "/api/oauth/callback?" + query.Encode()
	}
	old, current := cancelURL(), cancelURL()
	sendAdminRequest(t, browser, http.MethodGet, base, old, admin, "", http.StatusBadRequest).Body.Close()
	response := sendAdminRequest(t, browser, http.MethodGet, base, current, admin, "", http.StatusSeeOther)
	response.Body.Close()
	if response.Header.Get("Location") != "/servers/notes/overview?oauth=denied" {
		t.Fatal("the canceled sign-in did not return to the server details")
	}
	sendAdminRequest(t, browser, http.MethodGet, base, current, admin, "", http.StatusBadRequest).Body.Close()
}

func authorizeInBrowser(t *testing.T, base, issuer, admin string) string {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: jar, Timeout: 15 * time.Second, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		req.Header.Del("Authorization")
		if req.URL.Scheme+"://"+req.URL.Host != issuer {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	authorizationURL, err := url.Parse(startBrowserSignIn(t, browser, base, admin))
	if err != nil || authorizationURL.Query().Get("client_id") == "" {
		t.Fatal("the authorization URL has no client ID")
	}
	response, err := browser.Get(authorizationURL.String())
	if err != nil {
		t.Fatal(err)
	}
	var prompts []string
	for response.StatusCode == http.StatusUnauthorized && len(prompts) < 3 {
		page := response.Request.URL
		prompt, err := io.ReadAll(io.LimitReader(response.Body, 128))
		response.Body.Close()
		if err != nil || !strings.HasPrefix(page.Path, "/interaction/") || page.Scheme+"://"+page.Host != issuer {
			t.Fatal("sign-in prompt came from an unexpected origin or path")
		}
		prompts = append(prompts, string(prompt))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, page.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("owner", "owner-password")
		response, err = browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
	}
	defer response.Body.Close()
	callback, err := response.Location()
	if err != nil || response.StatusCode/100 != 3 || callback.Scheme+"://"+callback.Host != base || callback.Path != "/api/oauth/callback" {
		msg, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		t.Fatalf("provider returned HTTP %d without a gateway callback: %s", response.StatusCode, msg)
	}
	if !slices.Equal(prompts, []string{"login", "consent"}) {
		t.Fatalf("upstream sign-in prompts: %v", prompts)
	}
	path := callback.RequestURI()
	sendAdminRequest(t, http.DefaultClient, http.MethodGet, base, path, admin, "", http.StatusBadRequest).Body.Close()
	originalCookies := jar.Cookies(callback)
	sendAdminRequest(t, browser, http.MethodGet, base, path, admin, "", http.StatusSeeOther).Body.Close()
	// Replay the exact original cookies as well as the original response.
	jar.SetCookies(callback, originalCookies)
	sendAdminRequest(t, browser, http.MethodGet, base, path, admin, "", http.StatusBadRequest).Body.Close()
	return authorizationURL.Query().Get("client_id")
}

func echoThroughAgent(t *testing.T, base, token, name string, wantSuccess bool) {
	t.Helper()
	message := rand.Text()
	callThroughAgent(t, base, token, name, "notes_echo", testmcp.EchoInput{Message: message}, message, wantSuccess)
}

func callThroughAgent(t *testing.T, base, token, name, tool string, args any, want string, wantSuccess bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: name, Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: base + "/mcp", DisableStandaloneSSE: true,
		HTTPClient: oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	reply, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if !wantSuccess {
		if err == nil && !reply.IsError {
			t.Fatal("the upstream tool was callable without the required grant")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if reply.IsError || len(reply.Content) != 1 {
		t.Fatalf("%s failed", tool)
	}
	content, ok := reply.Content[0].(*mcp.TextContent)
	if !ok || content.Text != want {
		t.Fatalf("unexpected result from %s", tool)
	}
}

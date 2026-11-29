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
	for _, registration := range []string{"dynamic", "preregistered", "switch-account", "tool-triggered", "proactive", "paste-dynamic", "paste-preregistered"} {
		t.Run(registration, func(t *testing.T) {
			dir := isolated(t)
			agents := []string{rand.Text(), rand.Text()}
			credentials := filepath.Join(dir, "access.json")
			body, err := json.Marshal(map[string]map[string]string{"agents": {"editor": agents[0], "terminal": agents[1]}})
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
			console, consoleClient := base, http.DefaultClient
			redirect := base + "/api/oauth/callback"
			paste := strings.HasPrefix(registration, "paste-")
			if paste {
				console, consoleClient = publicHTTPConsole(t, base)
				redirect = "http://127.0.0.1:7788/api/oauth/callback"
			}
			if registration == "paste-preregistered" {
				redirect = "http://localhost:31862/oauth/finish"
			}
			mux := http.NewServeMux()
			protected := httptest.NewUnstartedServer(mux)
			resource := "http://" + protected.Listener.Addr().String() + "/mcp"
			issuer := startIdentityProvider(t, resource, redirect)
			issuers := []string{issuer}
			if registration == "preregistered" {
				// The registration belongs to the second advertised issuer.
				issuers = []string{startIdentityProvider(t, resource, base+"/api/oauth/callback"), issuer}
			}
			toolsOnly := registration == "tool-triggered" || registration == "proactive"
			upstream := protectEchoServer(mux, issuer, resource, issuers, toolsOnly)
			protected.Start()
			t.Cleanup(func() { stop(); protected.Close() })

			oauth := map[string]string{}
			if registration == "preregistered" || registration == "paste-preregistered" {
				oauth = map[string]string{"issuer": issuer, "clientId": "registered", "clientSecret": "registered-password"}
				if paste {
					oauth["redirectUri"] = redirect
				}
			}
			entry, err := json.Marshal(map[string]any{"name": "notes", "server": map[string]any{
				"transport": "streamable-http", "url": resource, "oauth": oauth, "exposedTools": []string{"echo", "sleep"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			sendManagementRequest(t, consoleClient, http.MethodPost, console, "/api/servers", string(entry), http.StatusCreated).Body.Close()
			if toolsOnly {
				waitForState(t, hostPort(t, base), "notes", "connected")
			}
			if registration == "tool-triggered" {
				echoThroughAgent(t, base, agents[0], "editor", false)
			}
			if registration == "dynamic" {
				cancelBrowserSignIn(t, base)
			}
			var clientID string
			if paste {
				authorizeByPasting(t, consoleClient, console, issuer, redirect, registration == "paste-dynamic")
			} else {
				clientID = authorizeInBrowser(t, base, issuer, "owner", false)
			}
			echoThroughAgent(t, base, agents[0], "editor", true)
			first := upstream.lastPost.Load()
			echoThroughAgent(t, base, agents[1], "terminal", true)
			if first == nil || upstream.lastPost.Load().token != first.token {
				t.Fatal("the two agents did not share the upstream access token")
			}
			if registration == "switch-account" {
				if first.account != "owner" || first.session == "" {
					t.Fatal("the first account did not establish an upstream session")
				}
				authorizeInBrowser(t, base, issuer, "second", true)
				echoThroughAgent(t, base, agents[1], "terminal", true)
				current := upstream.lastPost.Load()
				if current.account != "owner" || current.session != first.session || upstream.lastDelete.Load() != nil {
					t.Fatal("declining the account switch interrupted the original session")
				}
				authorizeInBrowser(t, base, issuer, "second", false)
				closed := upstream.lastDelete.Load()
				if closed == nil {
					t.Fatal("the gateway did not send DELETE for the original session")
				}
				if closed.session != first.session {
					t.Fatal("the gateway sent DELETE for a different session")
				}
				if closed.account != "owner" || closed.status != http.StatusNoContent {
					t.Fatalf("old session DELETE authenticated as %q and returned HTTP %d", closed.account, closed.status)
				}
				echoThroughAgent(t, base, agents[0], "editor", true)
				current = upstream.lastPost.Load()
				if current.account != "second" || current.session == "" || current.session == first.session {
					t.Fatal("the agent did not use a new session belonging to the second account")
				}
			}
			if registration == "tool-triggered" {
				callThroughAgent(t, base, agents[1], "terminal", "notes_sleep", map[string]int{"seconds": 0}, "slept", false)
				if authorizeInBrowser(t, base, issuer, "owner", false) != clientID {
					t.Fatal("requesting additional scopes registered a new OAuth client")
				}
				callThroughAgent(t, base, agents[1], "terminal", "notes_sleep", map[string]int{"seconds": 0}, "slept", true)
				echoThroughAgent(t, base, agents[0], "editor", true)
			}
			if registration == "dynamic" {
				// The provider sets a 14-second lifetime. oauth2 refreshes
				// within ten seconds of expiry, before the access token expires.
				initialExpiry := readTokenExpiry(t, base)
				time.Sleep(5 * time.Second)
				echoThroughAgent(t, base, agents[0], "editor", true)
				rotated := upstream.lastPost.Load()
				if rotated.token == first.token {
					t.Fatal("the first access token was not refreshed")
				}
				rotatedExpiry := readTokenExpiry(t, base)
				if !rotatedExpiry.After(initialExpiry) {
					t.Fatal("the console did not receive the refreshed access token deadline")
				}
				stop()
				base, _ = launch()
				console = base
				waitForState(t, hostPort(t, base), "notes", "connected")
				if readTokenExpiry(t, base).Before(rotatedExpiry) {
					t.Fatal("the console lost the new deadline when the gateway restarted")
				}
				time.Sleep(5 * time.Second)
				echoThroughAgent(t, base, agents[1], "terminal", true)
				if upstream.lastPost.Load().token == rotated.token {
					t.Fatal("the restarted gateway did not refresh the account again")
				}
			}
			sendManagementRequest(t, consoleClient, http.MethodDelete, console, "/api/servers/notes/oauth", "", http.StatusNoContent).Body.Close()
			echoThroughAgent(t, base, agents[0], "editor", false)
		})
	}
}

func readTokenExpiry(t *testing.T, base string) time.Time {
	t.Helper()
	resp := sendManagementRequest(t, http.DefaultClient, http.MethodGet, base, "/api/servers/notes", "", http.StatusOK)
	defer resp.Body.Close()
	var view struct{ TokenExpiry json.RawMessage }
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	var expiry struct {
		AccessExpiresAt  time.Time
		HasRefreshToken  bool
		RefreshExpiresAt time.Time
	}
	// Any additional member, including a raw credential, would reach the browser.
	decoder := json.NewDecoder(bytes.NewReader(view.TokenExpiry))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&expiry); err != nil {
		t.Fatal("invalid or unexpected fields in the public token expiry")
	}
	if !expiry.HasRefreshToken || expiry.AccessExpiresAt.IsZero() || !expiry.RefreshExpiresAt.After(expiry.AccessExpiresAt) {
		t.Fatal("the console did not receive the deadlines of both issued tokens")
	}
	return expiry.AccessExpiresAt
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

type upstreamPost struct {
	account, session, token string
}

type upstreamDelete struct {
	account, session string
	status           int
}

type observedOAuthRequests struct {
	lastPost   atomic.Pointer[upstreamPost]
	lastDelete atomic.Pointer[upstreamDelete]
}

type deleteResponse struct {
	http.ResponseWriter
	status int
}

func (w *deleteResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func protectEchoServer(mux *http.ServeMux, issuer, resource string, issuers []string, toolsOnly bool) *observedOAuthRequests {
	observed := new(observedOAuthRequests)
	metadata := "/.well-known/oauth-protected-resource/mcp"
	mux.Handle(metadata, auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource: resource, AuthorizationServers: issuers, ScopesSupported: []string{"tools"},
	}))
	verify := func(ctx context.Context, token string, request *http.Request) (*auth.TokenInfo, error) {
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
		if !info.Active || info.Audience != resource || (info.Subject != "owner" && info.Subject != "second") {
			return nil, auth.ErrInvalidToken
		}
		if request.Method == http.MethodPost {
			observed.lastPost.Store(&upstreamPost{
				account: info.Subject,
				session: request.Header.Get("Mcp-Session-Id"),
				token:   token,
			})
		}
		return &auth.TokenInfo{UserID: info.Subject, Scopes: strings.Fields(info.Scope), Expiration: time.Unix(info.Expiry, 0)}, nil
	}
	public := testmcp.Handler(testmcp.ModeFull)
	serveSession := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			public.ServeHTTP(w, r)
			return
		}
		response := &deleteResponse{ResponseWriter: w}
		public.ServeHTTP(response, r)
		observed.lastDelete.Store(&upstreamDelete{
			account: auth.TokenInfoFromContext(r.Context()).UserID,
			session: r.Header.Get("Mcp-Session-Id"),
			status:  response.status,
		})
	})
	protected := func(scope string) http.Handler {
		return auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{
			Scopes: []string{scope}, ResourceMetadataURL: strings.TrimSuffix(resource, "/mcp") + metadata,
		})(serveSession)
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
	return observed
}

func sendManagementRequest(t *testing.T, client *http.Client, method, base, path, body string, want int) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet {
		req.Header.Set("Origin", base)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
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

type browserSignIn struct {
	URL         string `json:"url"`
	Mode        string `json:"mode"`
	RedirectURI string `json:"redirectUri"`
}

func startBrowserSignIn(t *testing.T, client *http.Client, base string) browserSignIn {
	t.Helper()
	start := sendManagementRequest(t, client, http.MethodPost, base, "/api/servers/notes/oauth/login", "", http.StatusOK)
	defer start.Body.Close()
	var link browserSignIn
	if err := json.NewDecoder(start.Body).Decode(&link); err != nil {
		t.Fatal(err)
	}
	return link
}

func cancelBrowserSignIn(t *testing.T, base string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: jar, Timeout: 15 * time.Second}
	cancelURL := func() string {
		t.Helper()
		consent, err := url.Parse(startBrowserSignIn(t, browser, base).URL)
		if err != nil || consent.Query().Get("state") == "" {
			t.Fatal("the sign-in URL needs OAuth state")
		}
		query := url.Values{"state": {consent.Query().Get("state")}, "error": {"access_denied"}}
		return "/api/oauth/callback?" + query.Encode()
	}
	old, current := cancelURL(), cancelURL()
	sendManagementRequest(t, browser, http.MethodGet, base, old, "", http.StatusBadRequest).Body.Close()
	response := sendManagementRequest(t, browser, http.MethodGet, base, current, "", http.StatusSeeOther)
	response.Body.Close()
	if response.Header.Get("Location") != "/servers/notes/overview?oauth=denied" {
		t.Fatal("the canceled sign-in did not return to the server details")
	}
	sendManagementRequest(t, browser, http.MethodGet, base, current, "", http.StatusBadRequest).Body.Close()
}

func authorizeInBrowser(t *testing.T, base, issuer, account string, deny bool) string {
	t.Helper()
	browser := signInBrowser(t, http.DefaultClient, issuer)
	start := startBrowserSignIn(t, browser, base)
	redirect := base + "/api/oauth/callback"
	if start.Mode != "redirect" || start.RedirectURI != redirect {
		t.Fatalf("loopback console offered mode %q with redirect %q", start.Mode, start.RedirectURI)
	}
	callback, clientID := visitConsent(t, browser, issuer, start, account, deny)
	path := callback.RequestURI()
	sendManagementRequest(t, http.DefaultClient, http.MethodGet, base, path, "", http.StatusBadRequest).Body.Close()
	originalCookies := browser.Jar.Cookies(callback)
	response := sendManagementRequest(t, browser, http.MethodGet, base, path, "", http.StatusSeeOther)
	response.Body.Close()
	wantLocation := "/servers/notes/overview"
	if deny {
		wantLocation += "?oauth=denied"
	}
	if response.Header.Get("Location") != wantLocation {
		t.Fatalf("authorization callback did not redirect to %s", wantLocation)
	}
	// Replay the exact original cookies as well as the original response.
	browser.Jar.SetCookies(callback, originalCookies)
	sendManagementRequest(t, browser, http.MethodGet, base, path, "", http.StatusBadRequest).Body.Close()
	return clientID
}

func signInBrowser(t *testing.T, client *http.Client, issuer string) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Transport: client.Transport, Timeout: 15 * time.Second, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		req.Header.Del("Authorization")
		if req.URL.Scheme+"://"+req.URL.Host != issuer {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

func visitConsent(t *testing.T, browser *http.Client, issuer string, start browserSignIn, account string, deny bool) (*url.URL, string) {
	t.Helper()
	authorizationURL, err := url.Parse(start.URL)
	if err != nil || authorizationURL.Scheme+"://"+authorizationURL.Host != issuer || authorizationURL.Query().Get("client_id") == "" ||
		authorizationURL.Query().Get("redirect_uri") != start.RedirectURI {
		t.Fatal("the authorization URL does not identify the selected issuer, registered client and redirect URI")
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
		if deny && string(prompt) == "consent" {
			page.RawQuery = "decision=deny"
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, page.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(account, account+"-password")
		response, err = browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
	}
	defer response.Body.Close()
	callback, err := response.Location()
	if err != nil || response.StatusCode/100 != 3 || callback.Scheme+"://"+callback.Host+callback.EscapedPath() != start.RedirectURI {
		msg, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		t.Fatalf("provider returned HTTP %d without a gateway callback: %s", response.StatusCode, msg)
	}
	if !slices.Equal(prompts, []string{"login", "consent"}) {
		t.Fatalf("upstream sign-in prompts: %v", prompts)
	}
	return callback, authorizationURL.Query().Get("client_id")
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

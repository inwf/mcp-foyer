package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-foyer/internal/config"
	"mcp-foyer/internal/testmcp"
)

func TestCancelingAnAccountSwitchWhileClosingTheOldSessionKeepsItsSavedCredentials(t *testing.T) {
	deleting, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	notes := testmcp.Handler(testmcp.ModeToolsOnly)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			close(deleting)
			<-release
		}
		notes.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	m := NewAuthorizedManager("test", nil, nil, dir)
	t.Cleanup(m.CloseAll)
	t.Cleanup(resume)
	cfg := config.MCPServer{Transport: config.TransportStreamableHTTP, URL: server.URL, OAuth: &config.OAuth{}}
	m.Apply(config.Config{MCPServers: map[string]config.MCPServer{"notes": cfg}})
	conn, _ := m.Get("notes")
	previous := grantedAccount()
	if err := conn.grant.saveLogin(0, previous); err != nil {
		t.Fatal(err)
	}
	if err := m.Connect(t.Context(), "notes", config.Startup{}); err != nil {
		t.Fatal(err)
	}
	revision, _, err := conn.grant.beginLogin()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.reconnectAuthorized(ctx, conn, revision, grantedAccount()) }()
	select {
	case <-deleting:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream did not receive the session DELETE")
	}
	cancel()
	resume()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceling the account switch returned %v", err)
	}
	saved, err := newGrant(dir, "notes", cfg).token(t.Context(), http.DefaultClient, "")
	if err != nil || saved.AccessToken != previous.Token.AccessToken {
		t.Fatalf("the previous account could not be reused after restart: %v", err)
	}
}

func TestEditingRemovingAndStoppingAnAuthorizedUpstreamClosesItsRemoteSession(t *testing.T) {
	for _, action := range []string{"edit", "remove", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			account := grantedAccount()
			deleting := make(chan string, 1)
			release := make(chan struct{})
			finishDelete := sync.OnceFunc(func() { close(release) })
			notes := testmcp.Handler(testmcp.ModeToolsOnly)
			mux := http.NewServeMux()
			mux.Handle("/public", testmcp.Handler(testmcp.ModeToolsOnly))
			mux.HandleFunc("/notes", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+account.Token.AccessToken {
					http.Error(w, "authorization required", http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodDelete {
					deleting <- r.Header.Get("Mcp-Session-Id")
					<-release
				}
				notes.ServeHTTP(w, r)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			dir := t.TempDir()
			m := NewAuthorizedManager("test", nil, nil, dir)
			t.Cleanup(m.CloseAll)
			t.Cleanup(finishDelete)
			protected := config.MCPServer{
				Transport: config.TransportStreamableHTTP, URL: server.URL + "/notes", OAuth: &config.OAuth{},
			}
			cfg := config.Config{MCPServers: map[string]config.MCPServer{
				"notes": protected, "public": {Transport: config.TransportStreamableHTTP, URL: server.URL + "/public"},
			}}
			m.Apply(cfg)
			old, _ := m.Get("notes")
			if err := old.grant.saveLogin(0, account); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"notes", "public"} {
				if err := m.Connect(t.Context(), name, config.Startup{}); err != nil {
					t.Fatal(err)
				}
			}
			pending, _, err := old.grant.beginLogin()
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				switch action {
				case "edit":
					protected.Timeout = time.Minute
					cfg.MCPServers["notes"] = protected
					m.Apply(cfg)
				case "remove":
					delete(cfg.MCPServers, "notes")
					m.Apply(cfg)
				case "shutdown":
					m.CloseAll()
				}
			}()
			select {
			case id := <-deleting:
				if id == "" {
					t.Fatal("authenticated DELETE omitted the upstream session ID")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("upstream did not receive an authenticated DELETE")
			}
			if action != "shutdown" {
				if err := old.grant.saveLogin(pending, grantedAccount()); !errors.Is(err, errGrantChanged) {
					t.Errorf("browser login during remote session cleanup returned %v", err)
				}
				// A remote server can take time to release its session. The
				// other MCP server must still handle an Agent's tool call.
				called := make(chan error, 1)
				go func() {
					result, err := m.CallTool(t.Context(), "public", "echo", testmcp.EchoInput{Message: "hello"})
					if err == nil {
						if result.IsError || len(result.Content) != 1 {
							err = errors.New("echo did not return a successful result")
						} else if reply, ok := result.Content[0].(*mcp.TextContent); !ok || reply.Text != "hello" {
							err = errors.New("echo did not return the message")
						}
					}
					called <- err
				}()
				select {
				case err := <-called:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(5 * time.Second):
					t.Error("unrelated tool call blocked on remote session cleanup")
				}
			}
			finishDelete()
			<-done
			if action != "shutdown" {
				if err := old.Connect(t.Context()); !errors.Is(err, ErrNotConnected) {
					t.Errorf("retired connection could be reopened: %v", err)
				}
			}
			saved := &Conn{grant: newGrant(dir, "notes", protected)}
			if authorized, _ := saved.AuthorizationStatus(); authorized != (action != "remove") {
				t.Errorf("saved authorization after %s = %v", action, authorized)
			}
		})
	}
}

func TestASlowAuthorizationServerDoesNotBlockOtherServersDuringAnEdit(t *testing.T) {
	refreshing := make(chan struct{})
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	mux := http.NewServeMux()
	mux.Handle("/mcp", testmcp.Handler(testmcp.ModeToolsOnly))
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-refreshing:
		default:
			close(refreshing)
		}
		<-release
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	m := NewAuthorizedManager("test", nil, nil, t.TempDir())
	t.Cleanup(m.CloseAll)
	t.Cleanup(resume)
	cfg := config.Config{MCPServers: map[string]config.MCPServer{
		"notes":  {Transport: config.TransportStreamableHTTP, URL: server.URL + "/mcp", OAuth: &config.OAuth{}},
		"public": {Transport: config.TransportStreamableHTTP, URL: server.URL + "/mcp"},
	}}
	m.Apply(cfg)
	old, _ := m.Get("notes")
	account := grantedAccount()
	account.Client.Endpoint.TokenURL = server.URL + "/token"
	if err := old.grant.saveLogin(0, account); err != nil {
		t.Fatal(err)
	}
	if err := m.Connect(t.Context(), "notes", config.Startup{}); err != nil {
		t.Fatal(err)
	}
	expired := *account.Token
	expired.Expiry = time.Now().Add(-time.Minute)
	renew := *account
	renew.Token = &expired
	if err := old.grant.saveLogin(0, &renew); err != nil {
		t.Fatal(err)
	}
	delete(cfg.MCPServers, "notes")
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Apply(cfg)
	}()
	select {
	case <-refreshing:
	case <-time.After(5 * time.Second):
		t.Fatal("session cleanup did not try to renew the expired account")
	}
	connected := make(chan error, 1)
	go func() { connected <- m.Connect(t.Context(), "public", config.Startup{}) }()
	select {
	case err := <-connected:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("another MCP server could not connect while the access token was refreshing")
	}
	resume()
	<-done
}

func TestShutdownFinishesWhenAnUpstreamDoesNotAnswerItsSessionDelete(t *testing.T) {
	notes := testmcp.Handler(testmcp.ModeToolsOnly)
	deleting := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			close(deleting)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		notes.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	m := NewAuthorizedManager("test", nil, nil, t.TempDir())
	t.Cleanup(m.CloseAll)
	t.Cleanup(func() { close(release) })
	m.Apply(config.Config{MCPServers: map[string]config.MCPServer{"notes": {
		Transport: config.TransportStreamableHTTP, URL: server.URL, OAuth: &config.OAuth{}, Timeout: 500 * time.Millisecond,
	}}})
	conn, _ := m.Get("notes")
	if err := conn.grant.saveLogin(0, grantedAccount()); err != nil {
		t.Fatal(err)
	}
	if err := m.Connect(t.Context(), "notes", config.Startup{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { m.CloseAll(); close(done) }()
	select {
	case <-deleting:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive the session DELETE")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown outlasted the unavailable upstream's timeout")
	}
}

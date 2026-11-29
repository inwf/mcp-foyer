package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"mcp-foyer/internal/config"
	"mcp-foyer/internal/testmcp"
)

func TestTheBrowserRequestsExplicitConsentOnlyForOfflineAccess(t *testing.T) {
	for _, tc := range []struct {
		scopes []string
		prompt string
	}{
		{[]string{"tools"}, ""},
		{[]string{"offline_access", "tools"}, "consent"},
	} {
		t.Run(strings.Join(tc.scopes, "+"), func(t *testing.T) {
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			resource := server.URL + "/mcp"
			mux.Handle("/mcp", testmcp.Handler(testmcp.ModeToolsOnly))
			mux.Handle("/.well-known/oauth-protected-resource/mcp", auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
				Resource: resource, AuthorizationServers: []string{server.URL}, ScopesSupported: tc.scopes,
			}))
			cfg := config.MCPServer{
				Transport: config.TransportStreamableHTTP, URL: resource,
				OAuth: &config.OAuth{Issuer: server.URL, ClientID: "foyer"},
			}
			manager := NewAuthorizedManager("test", nil, nil, t.TempDir())
			t.Cleanup(manager.CloseAll)
			manager.Apply(config.Config{MCPServers: map[string]config.MCPServer{"notes": cfg}})
			conn, _ := manager.Get("notes")
			err := manager.Authorize(t.Context(), conn, server.URL+"/callback", func(_ context.Context, prompt AuthorizationPrompt) (*auth.AuthorizationResult, error) {
				target, err := url.Parse(prompt.URL)
				if err != nil {
					t.Fatal(err)
				}
				query := target.Query()
				if got := strings.Fields(query.Get("scope")); !slices.Equal(got, tc.scopes) {
					t.Errorf("authorization scopes = %v, want %v", got, tc.scopes)
				}
				if got := query.Get("prompt"); got != tc.prompt {
					t.Errorf("authorization prompt = %q, want %q", got, tc.prompt)
				}
				return nil, context.Canceled
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceling the browser authorization returned %v", err)
			}
		})
	}
}

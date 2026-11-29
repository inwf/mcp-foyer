package config_test

import (
	"path/filepath"
	"testing"

	"mcp-foyer/internal/config"
)

func TestEnablingDynamicRegistrationSurvivesSavingAndReloading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.Default()
	server := config.DefaultMCPServer()
	server.Transport, server.URL = config.TransportStreamableHTTP, "https://example.org/mcp"
	cfg.MCPServers = map[string]config.MCPServer{"remote": server}
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	manager, err := config.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, settings := range []*config.OAuth{{}, nil} {
		server.OAuth = settings
		cfg.MCPServers["remote"] = server
		if err := config.Save(path, cfg); err != nil {
			t.Fatal(err)
		}
		changes, err := manager.Reload()
		if err != nil || len(changes) == 0 {
			t.Fatalf("reload did not detect the change to OAuth: %v", err)
		}
		if got := manager.Get().MCPServers["remote"].OAuth; (got == nil) != (settings == nil) {
			t.Fatalf("OAuth enabled after reload = %t, want %t", got != nil, settings != nil)
		}
	}
}

func TestOAuthRequiresAnUnambiguousUpstreamAndClientIdentity(t *testing.T) {
	server := config.DefaultMCPServer()
	server.Transport, server.URL = config.TransportStreamableHTTP, "http://[::1]/mcp"
	server.OAuth = &config.OAuth{}
	if err := config.ValidateServer("remote", server); err != nil {
		t.Fatal(err)
	}
	for field, change := range map[string]func(*config.MCPServer){
		"url":                func(s *config.MCPServer) { s.URL = "http://example.org/mcp" },
		"headers":            func(s *config.MCPServer) { s.Headers = map[string]string{"aUtHoRiZaTiOn": "key"} },
		"oauth":              func(s *config.MCPServer) { s.OAuth.ClientID = "client" },
		"oauth.clientSecret": func(s *config.MCPServer) { s.OAuth.ClientSecret = "secret" },
		"oauth.issuer": func(s *config.MCPServer) {
			s.OAuth.ClientID, s.OAuth.Issuer = "client", "https://user:password@example.org"
		},
	} {
		s := server.Clone()
		change(&s)
		err := config.ValidateServer("remote", s)
		if !hasField(fieldsOf(t, err), "mcpServers.remote."+field) {
			t.Errorf("expected a field error for %s, got %v", field, err)
		}
	}
}

func TestRegisteredClientsCanUseTheirOwnLoopbackCallback(t *testing.T) {
	server := config.DefaultMCPServer()
	server.Transport, server.URL = config.TransportStreamableHTTP, "https://tools.example/mcp"
	server.OAuth = &config.OAuth{Issuer: "https://issuer.example", ClientID: "registered"}
	for _, callback := range []string{"http://localhost:8765/callback", "http://[::1]/login/return", "http://127.0.0.1:49152/"} {
		server.OAuth.RedirectURI = callback
		if err := config.ValidateServer("remote", server); err != nil {
			t.Fatalf("registered callback %q: %v", callback, err)
		}
	}
	for _, callback := range []string{
		"/callback", "http://elsewhere.example/callback", "https://elsewhere.example/callback",
		"http://user@localhost/callback", "http://localhost/callback?state=saved",
		"http://localhost/callback#code", "http://localhost/callback#", "http://localhost:65536/callback",
		"http://[::1%25lo]/callback",
	} {
		server.OAuth.RedirectURI = callback
		err := config.ValidateServer("remote", server)
		if !hasField(fieldsOf(t, err), "mcpServers.remote.oauth.redirectUri") {
			t.Errorf("expected a callback field error for %q, got %v", callback, err)
		}
	}
	server.OAuth = &config.OAuth{RedirectURI: "http://localhost/callback"}
	if err := config.ValidateServer("remote", server); !hasField(fieldsOf(t, err), "mcpServers.remote.oauth.redirectUri") {
		t.Errorf("a callback override needs a registered client: %v", err)
	}
}

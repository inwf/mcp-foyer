package upstream

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"golang.org/x/oauth2"

	"mcp-foyer/internal/config"
	"mcp-foyer/internal/testmcp"
)

func grantedAccount() *oauthRecord {
	return &oauthRecord{
		Client: &oauth2.Config{ClientID: rand.Text(), Endpoint: oauth2.Endpoint{TokenURL: "https://accounts.example.org/token"}},
		Token:  &oauth2.Token{AccessToken: rand.Text(), RefreshToken: rand.Text(), Expiry: time.Now().Add(time.Hour)},
	}
}

func TestSavedOAuthCredentialsRemainPrivateAndBelongToOneServerAndTenant(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "oauth")
	cfg := config.MCPServer{URL: "https://example.org/mcp", OAuth: &config.OAuth{}, Headers: map[string]string{"X-Tenant": "team"}}
	g := newGrant(dir, "tasks", cfg)
	rev, _, err := g.beginLogin()
	if err != nil {
		t.Fatal(err)
	}
	account := grantedAccount()
	if err := g.saveLogin(rev, account); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{dir: 0o700, g.path: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s has permissions %o, want %o", path, info.Mode().Perm(), mode)
		}
	}
	reloaded := newGrant(dir, "tasks", cfg)
	token, err := reloaded.token(t.Context(), http.DefaultClient, "")
	if err != nil || token.AccessToken != account.Token.AccessToken || token.RefreshToken != account.Token.RefreshToken {
		t.Fatalf("the persisted account could not be reused: %v", err)
	}
	otherPath := cfg.Clone()
	otherPath.URL += "/other"
	otherClient := cfg.Clone()
	otherClient.OAuth.ClientID = "other"
	otherTenant := cfg.Clone()
	otherTenant.Headers["X-Tenant"] = "other"
	for _, grant := range []*oauthGrant{
		newGrant(dir, "other", cfg), newGrant(dir, "tasks", otherPath),
		newGrant(dir, "tasks", otherClient), newGrant(dir, "tasks", otherTenant),
	} {
		if _, err := grant.token(t.Context(), http.DefaultClient, ""); !errors.Is(err, errLoginRequired) {
			t.Errorf("a different upstream configuration could reuse the grant: %v", err)
		}
	}
}

func TestNewLoginsReuseOnlyTheRegistrationAndScopesOfTheDiscoveredResource(t *testing.T) {
	cfg := config.MCPServer{URL: "https://example.org/mcp", OAuth: &config.OAuth{}}
	dir := t.TempDir()
	record := grantedAccount()
	record.Issuer, record.Resource = "https://accounts.example.org", cfg.URL
	record.Client.RedirectURL = "https://foyer.example.org/api/oauth/callback"
	record.Scopes = []string{"notes.read"}
	if err := newGrant(dir, "tasks", cfg).saveLogin(0, record); err != nil {
		t.Fatal(err)
	}
	g := newGrant(dir, "tasks", cfg)
	for _, tt := range []struct {
		issuer, resource, redirect string
		registration, scopes       bool
	}{
		{record.Issuer, record.Resource, record.Client.RedirectURL, true, true},
		{record.Issuer, record.Resource, "https://other.example.org/callback", false, true},
		{"https://other.example.org", record.Resource, record.Client.RedirectURL, false, false},
		{record.Issuer, record.Resource + "/other", record.Client.RedirectURL, false, false},
	} {
		app, scopes, err := g.previousLogin(tt.issuer, tt.resource, tt.redirect)
		if err != nil || (app != nil && app.ClientID == record.Client.ClientID) != tt.registration || slices.Equal(scopes, record.Scopes) != tt.scopes {
			t.Errorf("reusing registration and scopes for %s at %s via %s: %v", tt.resource, tt.issuer, tt.redirect, err)
		}
	}
}

func TestOnlyTheCurrentRefreshTokenRetainsItsReportedDeadline(t *testing.T) {
	now := time.Now()
	original := grantedAccount().Token
	withLifetime := original.WithExtra(map[string]any{"refresh_token_expires_in": float64(300)})
	var record oauthRecord
	record.setToken(withLifetime, now)
	first := now.Add(5 * time.Minute)
	if !record.RefreshExpiresAt.Equal(first) {
		t.Fatal("the provider's refresh lifetime was not recorded at receipt")
	}
	record.setToken(original, now.Add(time.Minute))
	if !record.RefreshExpiresAt.Equal(first) {
		t.Fatal("an unchanged token lost its known deadline on refresh")
	}
	rotated := grantedAccount().Token
	record.setToken(rotated, now)
	if !record.RefreshExpiresAt.IsZero() {
		t.Fatal("a rotated refresh token inherited the previous token's deadline")
	}
	record.setToken(rotated.WithExtra(map[string]any{"refresh_expires_in": "60"}), now)
	if !record.RefreshExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatal("the new deadline in a string-valued refresh response was ignored")
	}
	record.setToken(rotated.WithExtra(map[string]any{"refresh_expires_in": float64(0)}), now)
	if !record.RefreshExpiresAt.IsZero() {
		t.Fatal("an offline token with no deadline was reported as expiring")
	}
}

func TestTheConsoleReadsJWTDeadlinesFromTheCurrentAndPreviouslySavedTokens(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(claims jwt.MapClaims) string {
		t.Helper()
		raw, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	now := time.Now().UTC().Truncate(time.Second)
	access, refresh := now.Add(time.Hour), now.Add(24*time.Hour)
	accessJWT := sign(jwt.MapClaims{"exp": access.Unix()})
	refreshJWT := sign(jwt.MapClaims{"exp": refresh.Unix()})
	grant := newGrant(t.TempDir(), "notes", config.MCPServer{OAuth: &config.OAuth{}})
	conn := &Conn{grant: grant}
	record := grantedAccount()
	record.setToken(&oauth2.Token{AccessToken: accessJWT, RefreshToken: refreshJWT}, now)
	if err := grant.saveLogin(0, record); err != nil {
		t.Fatal(err)
	}
	check := func(conn *Conn, wantAccess, wantRefresh time.Time, hasRefresh bool) {
		t.Helper()
		_, info := conn.AuthorizationStatus()
		if info == nil || !info.AccessExpiresAt.Equal(wantAccess) || !info.RefreshExpiresAt.Equal(wantRefresh) || info.HasRefreshToken != hasRefresh {
			t.Fatalf("unexpected console expiry: %+v", info)
		}
	}
	check(conn, access, refresh, true)
	check(&Conn{grant: &oauthGrant{path: grant.path}}, access, refresh, true)

	// Each token's explicit lifetime takes precedence independently.
	reportedAccess, reportedRefresh := now.Add(2*time.Hour), now.Add(48*time.Hour)
	record.setToken(&oauth2.Token{AccessToken: accessJWT, RefreshToken: refreshJWT, Expiry: reportedAccess}, now)
	check(conn, reportedAccess, refresh, true)
	record.setToken((&oauth2.Token{AccessToken: accessJWT, RefreshToken: refreshJWT}).WithExtra(
		map[string]any{"refresh_token_expires_in": reportedRefresh.Sub(now).Seconds()}), now)
	check(conn, access, reportedRefresh, true)

	// Rotation can replace a readable deadline with either another date
	// or an unknown one. Previously displayed dates must not carry over.
	record.setToken(&oauth2.Token{AccessToken: refreshJWT, RefreshToken: accessJWT}, now)
	check(conn, refresh, access, true)
	record.setToken(&oauth2.Token{AccessToken: rand.Text(), RefreshToken: sign(jwt.MapClaims{"iat": now.Unix()})}, now)
	check(conn, time.Time{}, time.Time{}, true)
	record.setToken(&oauth2.Token{AccessToken: sign(jwt.MapClaims{"exp": "invalid"})}, now)
	check(conn, time.Time{}, time.Time{}, false)
	record.setToken(&oauth2.Token{AccessToken: sign(jwt.MapClaims{"exp": int64(1) << 40})}, now)
	check(conn, time.Time{}, time.Time{}, false)

	// Decoding a claim for display must not change the credential that
	// the OAuth transport uses or invalidate an existing authorization.
	past := now.Add(-time.Hour)
	record.setToken(&oauth2.Token{AccessToken: sign(jwt.MapClaims{"exp": past.Unix()})}, now)
	check(conn, past, time.Time{}, false)
	if token, err := grant.token(t.Context(), http.DefaultClient, ""); err != nil || !token.Expiry.IsZero() {
		t.Fatal("displaying a JWT deadline changed the upstream grant")
	}
}

func TestAnOpenServerWithoutOAuthMetadataCanBeUsedAndReportsWhyLoginIsUnavailable(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/mcp", testmcp.Handler(testmcp.ModeFull))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := config.MCPServer{Transport: config.TransportStreamableHTTP, URL: server.URL + "/mcp", OAuth: &config.OAuth{}}
	m := NewAuthorizedManager("test", nil, nil, t.TempDir())
	m.Apply(config.Config{MCPServers: map[string]config.MCPServer{"notes": cfg}})
	conn, _ := m.Get("notes")
	t.Cleanup(m.CloseAll)
	if err := m.Connect(t.Context(), "notes", config.Startup{}); err != nil {
		t.Fatal(err)
	}
	err := m.Authorize(t.Context(), conn, server.URL+"/callback", func(context.Context, AuthorizationPrompt) (*auth.AuthorizationResult, error) {
		t.Fatal("an open server without OAuth metadata prompted for login")
		return nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), "no OAuth metadata") {
		t.Fatalf("sign-in on the open server returned %v", err)
	}
}

func TestACompletedBrowserLoginCannotRestoreAForgottenOrReplacedAccount(t *testing.T) {
	for _, action := range []string{"forget", "remove server", "change resource", "edit server timeout", "replace login"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.MCPServer{URL: "https://example.org/mcp", OAuth: &config.OAuth{}}
			conn := New("tasks", cfg, "test", Deps{})
			g := newGrant(dir, conn.Name(), cfg)
			conn.grant = g
			login, _, err := g.beginLogin()
			if err != nil {
				t.Fatal(err)
			}
			if err := g.saveLogin(login, grantedAccount()); err != nil {
				t.Fatal(err)
			}
			pending, _, err := g.beginLogin()
			if err != nil {
				t.Fatal(err)
			}
			current := g
			wantAuthorized := false
			switch action {
			case "forget":
				if err := conn.ForgetAuthorization(); err != nil {
					t.Fatal(err)
				}
			case "remove server":
				conn.retireOAuth(nil)
			case "change resource":
				cfg.URL += "/other"
				current = newGrant(dir, conn.Name(), cfg)
				conn.retireOAuth(current)
			case "edit server timeout":
				cfg.Timeout = time.Minute
				current = newGrant(dir, conn.Name(), cfg)
				conn.retireOAuth(current)
				wantAuthorized = true
			case "replace login":
				replacement, _, err := g.beginLogin()
				if err != nil {
					t.Fatal(err)
				}
				if err := g.saveLogin(replacement, grantedAccount()); err != nil {
					t.Fatal(err)
				}
				wantAuthorized = true
			}
			if err := g.saveLogin(pending, grantedAccount()); !errors.Is(err, errGrantChanged) {
				t.Errorf("sign-in started before %s returned %v", action, err)
			}
			restarted := &Conn{grant: newGrant(dir, conn.Name(), cfg)}
			if authorized, _ := restarted.AuthorizationStatus(); authorized != wantAuthorized {
				t.Errorf("authorization after restart = %v, want %v", authorized, wantAuthorized)
			}
		})
	}
}

func TestAnExpiredAccessTokenWithoutRefreshPermissionRequiresSignIn(t *testing.T) {
	cfg := config.MCPServer{URL: "https://example.org/mcp", OAuth: &config.OAuth{}}
	dir := t.TempDir()
	g := newGrant(dir, "tasks", cfg)
	account := grantedAccount()
	account.Token.Expiry = time.Now().Add(-time.Minute)
	account.Token.RefreshToken = ""
	if err := g.saveLogin(0, account); err != nil {
		t.Fatal(err)
	}
	pending, _, err := g.beginLogin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.token(context.Background(), http.DefaultClient, ""); !errors.Is(err, errLoginRequired) {
		t.Errorf("using expired authorization returned %v", err)
	}
	if _, err := newGrant(dir, "tasks", cfg).token(t.Context(), http.DefaultClient, ""); !errors.Is(err, errLoginRequired) {
		t.Errorf("expired credentials remained on disk: %v", err)
	}
	if err := g.saveLogin(pending, grantedAccount()); err != nil {
		t.Fatalf("expiry of the previous account interrupted the new sign-in: %v", err)
	}
}

package upstream

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"

	"mcp-foyer/internal/config"
)

var errLoginRequired = errors.New("OAuth authorization required: sign in from the server details page")
var errGrantChanged = errors.New("the server or its authorization changed during sign-in")

type oauthRecord struct {
	Client           *oauth2.Config `json:"client"`
	Token            *oauth2.Token  `json:"token"`
	Resource         string         `json:"resource"`
	Issuer           string         `json:"issuer"`
	Scopes           []string       `json:"scopes,omitempty"`
	RefreshExpiresAt time.Time      `json:"refreshExpiresAt,omitzero"`
}

// TokenExpiry contains only the metadata that may be shown in the console.
type TokenExpiry struct {
	AccessExpiresAt  time.Time `json:"accessExpiresAt,omitzero"`
	HasRefreshToken  bool      `json:"hasRefreshToken"`
	RefreshExpiresAt time.Time `json:"refreshExpiresAt,omitzero"`
}

// An unverified exp is a display hint. Keep it separate from oauth2.Token.Expiry,
// which controls authorization and refresh decisions.
func displayTokenExpiry(reported time.Time, raw string) time.Time {
	if !reported.IsZero() || raw == "" {
		return reported
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser(jwt.WithJSONNumber()).ParseUnverified(raw, claims); err != nil {
		return time.Time{}
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || exp == nil {
		return time.Time{}
	}
	at := exp.UTC()
	// A date outside RFC 3339's range would prevent the entire server view
	// from being serialized.
	if at.Year() < 0 || at.Year() > 9999 {
		return time.Time{}
	}
	return at
}

func (r *oauthRecord) setToken(token *oauth2.Token, receivedAt time.Time) {
	// A refresh response may retain the old token and omit its lifetime.
	// A replacement token cannot inherit the previous token's deadline.
	if r.Token == nil || token.RefreshToken == "" || token.RefreshToken != r.Token.RefreshToken {
		r.RefreshExpiresAt = time.Time{}
	}
	if token.RefreshToken != "" {
		for _, key := range []string{"refresh_token_expires_in", "refresh_expires_in"} {
			value := token.Extra(key)
			if value == nil || value == "" {
				continue
			}
			// The SDK returns numbers for JSON and form responses; some
			// providers send a decimal string. Keycloak uses zero for an
			// offline token without a published refresh deadline.
			r.RefreshExpiresAt = time.Time{}
			seconds, err := strconv.ParseFloat(fmt.Sprint(value), 64)
			if err == nil && seconds >= 0 && seconds <= float64(math.MaxInt64/int64(time.Second)) &&
				math.Trunc(seconds) == seconds && (seconds > 0 || key != "refresh_expires_in") {
				r.RefreshExpiresAt = receivedAt.Add(time.Duration(seconds) * time.Second)
			}
			break
		}
	}
	r.Token = token
	if granted, ok := token.Extra("scope").(string); ok {
		r.Scopes = strings.Fields(granted)
	}
}

// oauth2.Config.TokenSource constructs the refresh grant. The MCP resource
// indicator must accompany it even when the metadata identified a resource
// at a different path than the configured endpoint.
type resourceRefreshTransport struct {
	next     http.RoundTripper
	resource string
}

func (r resourceRefreshTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	defer req.Body.Close()
	if err := clone.ParseForm(); err != nil {
		return nil, err
	}
	clone.PostForm.Set("resource", r.resource)
	body := clone.PostForm.Encode()
	clone.Body = io.NopCloser(strings.NewReader(body))
	clone.ContentLength = int64(len(body))
	clone.GetBody = nil
	return r.next.RoundTrip(clone)
}

// A connection owns one grant. Login may wait for a browser while the
// operator changes the server, logs out, or starts another login. Its
// revision is checked again immediately before saving the new account.
type oauthGrant struct {
	mu        sync.Mutex
	path      string
	loaded    bool
	state     grantState
	revision  uint64
	record    *oauthRecord
	dirty     bool
	challenge *bearerChallenge
}

type grantState uint8

const (
	grantActive grantState = iota
	grantClosing
	grantRetired
)

func newGrant(dir, name string, cfg config.MCPServer) *oauthGrant {
	// Headers may select a tenant even when the resource URL stays the same.
	digest := sha256.New()
	fmt.Fprintf(digest, "%q\n%q\n%q\n%q\n%q\n", name, cfg.URL, cfg.OAuth.ClientID, cfg.OAuth.Issuer, cfg.OAuth.ClientSecret)
	for _, key := range slices.Sorted(maps.Keys(cfg.Headers)) {
		fmt.Fprintf(digest, "%q=%q\n", key, cfg.Headers[key])
	}
	return &oauthGrant{path: filepath.Join(dir, fmt.Sprintf("%x.json", digest.Sum(nil)))}
}

func (g *oauthGrant) loadLocked() error {
	if g.state == grantRetired {
		return errGrantChanged
	}
	if !g.loaded {
		data, err := os.ReadFile(g.path)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return fmt.Errorf("read OAuth credentials: %w", err)
		default:
			var record oauthRecord
			if err := json.Unmarshal(data, &record); err != nil {
				return fmt.Errorf("decode OAuth credentials: %w", err)
			}
			if record.Client == nil || record.Token == nil || record.Client.Endpoint.TokenURL == "" || record.Token.AccessToken == "" {
				return errors.New("incomplete saved OAuth credentials")
			}
			g.record = &record
		}
		g.loaded = true
	}
	if g.record == nil {
		return errLoginRequired
	}
	return nil
}

func (g *oauthGrant) write(record *oauthRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return config.WritePrivateFile(g.path, data)
}

func (g *oauthGrant) beginLogin() (uint64, *bearerChallenge, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state != grantActive {
		return 0, nil, errGrantChanged
	}
	g.revision++
	return g.revision, g.challenge, nil
}

func (g *oauthGrant) previousLogin(issuer, resource, redirect string) (*oauth2.Config, []string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.loadLocked(); err != nil {
		if errors.Is(err, errLoginRequired) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if g.record.Issuer != issuer || g.record.Resource != resource {
		return nil, nil, nil
	}
	scopes := slices.Clone(g.record.Scopes)
	// A dynamically registered client can only receive callbacks at
	// the address supplied when it was registered.
	if g.record.Client.RedirectURL != redirect {
		return nil, scopes, nil
	}
	return g.record.Client, scopes, nil
}

func (g *oauthGrant) loginCurrent(revision uint64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state == grantActive && revision == g.revision
}

func (g *oauthGrant) saveLogin(revision uint64, record *oauthRecord) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state != grantActive || revision != g.revision {
		return errGrantChanged
	}
	if err := g.write(record); err != nil {
		return err
	}
	g.record, g.loaded, g.dirty, g.challenge = record, true, false, nil
	return nil
}

func (g *oauthGrant) forgetLocked() error {
	if err := os.Remove(g.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove OAuth credentials: %w", err)
	}
	g.loaded, g.dirty, g.record, g.challenge = true, false, nil, nil
	return nil
}

func (g *oauthGrant) token(ctx context.Context, client *http.Client, rejected string) (*oauth2.Token, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.loadLocked(); err != nil {
		return nil, err
	}
	record := g.record
	current := record.Token
	if rejected == current.AccessToken || !current.Valid() {
		if current.RefreshToken == "" {
			if err := g.forgetLocked(); err != nil {
				return nil, err
			}
			return nil, errLoginRequired
		}
		// An upstream may reject an access token before its stated expiry.
		// Only the caller still holding that exact token forces renewal.
		expired := *current
		expired.Expiry = time.Now().Add(-time.Minute)
		refresh := *client
		refresh.Transport = resourceRefreshTransport{next: client.Transport, resource: record.Resource}
		// A redirect can change a token POST into a GET and lose its grant.
		refresh.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		ctx = context.WithValue(ctx, oauth2.HTTPClient, &refresh)
		token, err := record.Client.TokenSource(ctx, &expired).Token()
		if err != nil {
			var refused *oauth2.RetrieveError
			if errors.As(err, &refused) {
				if refused.ErrorCode == "invalid_grant" || refused.ErrorCode == "invalid_client" {
					if err := g.forgetLocked(); err != nil {
						return nil, err
					}
					return nil, errLoginRequired
				}
				return nil, fmt.Errorf("OAuth token endpoint returned HTTP %d", refused.Response.StatusCode)
			}
			return nil, errors.New("could not reach the OAuth token endpoint to refresh the credentials")
		}
		record.setToken(token, time.Now())
		g.dirty = true
	}
	// A provider may rotate its refresh token. Preserve the new value in
	// memory if the disk write fails so a retry saves the usable pair.
	if g.dirty {
		if err := g.write(record); err != nil {
			return nil, err
		}
		g.dirty = false
	}
	return record.Token, nil
}

func (c *Conn) AuthorizationStatus() (authorized bool, expiry *TokenExpiry) {
	if c.grant == nil {
		return false, nil
	}
	g := c.grant
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.loadLocked() != nil {
		return false, nil
	}
	token := g.record.Token
	return token.Valid() || token.RefreshToken != "", &TokenExpiry{
		AccessExpiresAt:  displayTokenExpiry(token.Expiry, token.AccessToken),
		HasRefreshToken:  token.RefreshToken != "",
		RefreshExpiresAt: displayTokenExpiry(g.record.RefreshExpiresAt, token.RefreshToken),
	}
}

func (c *Conn) ForgetAuthorization() error {
	if c.grant == nil {
		return errors.New("OAuth is not enabled for this server")
	}
	c.transition <- struct{}{}
	defer func() { <-c.transition }()
	// Session deletion is itself an authenticated MCP request.
	c.waitingForLogin.Store(true)
	c.closeSession(StateDisconnected)
	g := c.grant
	g.mu.Lock()
	if g.state != grantActive {
		g.mu.Unlock()
		return errGrantChanged
	}
	defer g.mu.Unlock()
	// Explicit logout cancels pending sign-ins. Expiry of the previous
	// account during browser consent or session cleanup does not.
	g.revision++
	return g.forgetLocked()
}

func (c *Conn) retireOAuth(next *oauthGrant) {
	g := c.grant
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.state = grantRetired
	if next == nil || next.path != g.path {
		if err := g.forgetLocked(); err != nil {
			c.deps.logger().Error("removing the old OAuth credentials failed", "error", err)
		}
	} else if g.dirty {
		// The provider has already rotated the old refresh token and a
		// pending disk write still belongs to this same resource.
		next.record, next.loaded, next.dirty = g.record, true, true
	}
}

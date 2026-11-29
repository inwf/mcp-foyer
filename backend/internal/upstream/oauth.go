package upstream

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"mcp-foyer/internal/config"
)

// A protected tool can request additional scopes after initialization.
// Keep its actual challenge so signing in can satisfy it without invoking
// the tool a second time. Request bodies and credentials are never retained.
type bearerChallenge struct {
	resource url.URL
	status   int
	headers  []string
}

func readChallenge(req *http.Request, resp *http.Response) *bearerChallenge {
	return &bearerChallenge{resource: *req.URL, status: resp.StatusCode, headers: resp.Header.Values("WWW-Authenticate")}
}

// The SDK asks this handler for a token on every MCP request, including
// stream reconnects and deletes. Interactive authorization only runs from
// the management interface.
type upstreamBearer struct {
	grant  *oauthGrant
	client *http.Client
}

func (b *upstreamBearer) TokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	token, err := b.grant.token(ctx, b.client, "")
	if errors.Is(err, errLoginRequired) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return oauth2.StaticTokenSource(token), nil
}

func (b *upstreamBearer) Authorize(ctx context.Context, req *http.Request, resp *http.Response) error {
	defer resp.Body.Close()
	challenge := readChallenge(req, resp)
	b.grant.mu.Lock()
	b.grant.challenge = challenge
	b.grant.mu.Unlock()
	if resp.StatusCode == http.StatusUnauthorized {
		_, err := b.grant.token(ctx, b.client, strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
		return err
	}
	return errLoginRequired
}

// oauthHTTPClient preserves the upstream's configured network route.
// Resource-specific headers belong only on requests to the resource.
func oauthHTTPClient(cfg config.MCPServer) (*http.Client, error) {
	cfg.Headers = nil
	client, err := httpClientFor(cfg)
	if err != nil {
		return nil, err
	}
	client.Timeout = 30 * time.Second
	client.CheckRedirect = sameOriginRedirect
	return client, nil
}

type challengeProbe struct {
	next     http.RoundTripper
	response chan *bearerChallenge
}

func (p *challengeProbe) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := p.next.RoundTrip(req)
	if err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode/100 == 2) {
		select {
		case p.response <- readChallenge(req, resp):
		default:
		}
	}
	return resp, err
}

func (c *Conn) probeChallenge(ctx context.Context) (*bearerChallenge, error) {
	client, err := httpClientFor(c.cfg)
	if err != nil {
		return nil, err
	}
	probe := &challengeProbe{next: client.Transport, response: make(chan *bearerChallenge, 1)}
	probeClient := *client
	probeClient.Transport = probe
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	prober := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: c.version}, nil)
	session, err := prober.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: c.cfg.URL, HTTPClient: &probeClient, DisableStandaloneSSE: true,
	}, nil)
	if session != nil {
		defer session.Close()
	}
	select {
	case challenge := <-probe.response:
		return challenge, nil
	default:
		if err != nil {
			return nil, errors.New("could not reach the MCP server to discover its authorization requirements")
		}
		return nil, errors.New("the upstream returned no MCP response")
	}
}

// AuthorizationPrompt lets the browser callback verify its state and issuer
// before consuming the pending sign-in.
type AuthorizationPrompt struct {
	URL           string
	State         string
	Issuer        string
	RequireIssuer bool
}

// OAuthRedirectURI is the exact loopback callback registered with the provider.
func (c *Conn) OAuthRedirectURI() string {
	if c.cfg.OAuth == nil {
		return ""
	}
	return c.cfg.OAuth.RedirectURI
}

// Authorize keeps the current MCP session available during browser sign-in.
// Once the exchange succeeds, it reconnects the upstream with the new grant.
func (m *Manager) Authorize(ctx context.Context, c *Conn, redirectURL string, fetch func(context.Context, AuthorizationPrompt) (*auth.AuthorizationResult, error)) error {
	if c.grant == nil {
		return errors.New("OAuth is not enabled for this server")
	}
	revision, challenge, err := c.grant.beginLogin()
	if err != nil {
		return err
	}
	if challenge == nil {
		challenge, err = c.probeChallenge(ctx)
		if err != nil {
			return err
		}
	}
	client, err := oauthHTTPClient(c.cfg)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	provider, resource, scopes, err := challenge.discover(ctx, client, c.cfg.OAuth.Issuer)
	if err != nil {
		return err
	}
	registered, granted, err := c.grant.previousLogin(provider.Issuer, resource, redirectURL)
	if err != nil {
		return err
	}
	application, err := loginClient(ctx, client, c.cfg.OAuth, provider, redirectURL, registered)
	if err != nil {
		return err
	}
	scopes = append(scopes, granted...)
	if slices.Contains(provider.ScopesSupported, "offline_access") {
		scopes = append(scopes, "offline_access")
	}
	slices.Sort(scopes)
	application.Scopes = slices.Compact(scopes)
	state, verifier := rand.Text(), oauth2.GenerateVerifier()
	options := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("resource", resource)}
	if slices.Contains(application.Scopes, "offline_access") {
		options = append(options, oauth2.ApprovalForce)
	}
	target := application.AuthCodeURL(state, options...)
	result, err := fetch(ctx, AuthorizationPrompt{
		URL: target, State: state, Issuer: provider.Issuer, RequireIssuer: provider.AuthorizationResponseIssParameterSupported,
	})
	if err != nil {
		return err
	}
	if result == nil || result.Code == "" || subtle.ConstantTimeCompare([]byte(result.State), []byte(state)) != 1 {
		return errors.New("invalid OAuth authorization response")
	}
	if (result.Iss != "" || provider.AuthorizationResponseIssParameterSupported) && result.Iss != provider.Issuer {
		return errors.New("the authorization response issuer did not match the discovered issuer")
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
	token, err := application.Exchange(ctx, result.Code, oauth2.VerifierOption(verifier), oauth2.SetAuthURLParam("resource", resource))
	if err != nil {
		var refused *oauth2.RetrieveError
		if errors.As(err, &refused) {
			return fmt.Errorf("OAuth token exchange failed with HTTP %d", refused.Response.StatusCode)
		}
		return errors.New("could not exchange the OAuth authorization code")
	}
	record := &oauthRecord{Client: application, Resource: resource, Issuer: provider.Issuer, Scopes: application.Scopes}
	record.setToken(token, time.Now())
	return m.reconnectAuthorized(ctx, c, revision, record)
}

func (b *bearerChallenge) discover(ctx context.Context, client *http.Client, registeredIssuer string) (*oauthex.AuthServerMeta, string, []string, error) {
	challenges, err := oauthex.ParseWWWAuthenticate(b.headers)
	if err != nil {
		return nil, "", nil, errors.New("the MCP server sent an invalid authentication challenge")
	}
	var advertised, scope, cause string
	for _, challenge := range challenges {
		if challenge.Scheme == "bearer" {
			if value := challenge.Params["resource_metadata"]; value != "" {
				advertised = value
			}
			if value := challenge.Params["scope"]; value != "" {
				scope = value
			}
			if value := challenge.Params["error"]; value != "" {
				cause = value
			}
		}
	}
	if b.status == http.StatusForbidden && cause != "insufficient_scope" && (cause != "" || scope == "") {
		return nil, "", nil, errors.New("the upstream denied the request without offering additional OAuth scopes")
	}
	resource := b.resource.String()
	root := b.resource.Scheme + "://" + b.resource.Host
	wellKnown := root + "/.well-known/oauth-protected-resource"
	issuer := root
	var metadata *oauthex.ProtectedResourceMetadata
	// Each RFC 9728 location has a matching resource identifier. The SDK
	// validates that the returned resource actually belongs to this endpoint.
	for _, candidate := range []struct{ address, resource string }{
		{advertised, resource}, {wellKnown + b.resource.EscapedPath(), resource}, {wellKnown, root},
	} {
		if candidate.address == "" || config.ValidateOAuthURL(candidate.address) != nil {
			continue
		}
		metadata, err = oauthex.GetProtectedResourceMetadata(ctx, candidate.address, candidate.resource, client)
		if err == nil {
			if len(metadata.AuthorizationServers) == 0 {
				return nil, "", nil, errors.New("the MCP resource metadata names no authorization server")
			}
			issuer, resource = metadata.AuthorizationServers[0], metadata.Resource
			if registeredIssuer != "" {
				i := slices.IndexFunc(metadata.AuthorizationServers, func(other string) bool {
					return strings.TrimSuffix(other, "/") == strings.TrimSuffix(registeredIssuer, "/")
				})
				if i < 0 {
					return nil, "", nil, errors.New("the MCP resource does not advertise the registered OAuth issuer")
				}
				issuer = metadata.AuthorizationServers[i]
			}
			if scope == "" {
				scope = strings.Join(metadata.ScopesSupported, " ")
			}
			break
		}
	}
	if err := config.ValidateOAuthURL(issuer); err != nil {
		return nil, "", nil, fmt.Errorf("invalid OAuth issuer: %w", err)
	}
	provider, err := auth.GetAuthServerMetadata(ctx, issuer, client)
	if err != nil {
		return nil, "", nil, errors.New("could not read the OAuth authorization server metadata")
	}
	if provider == nil {
		if metadata == nil && b.status/100 == 2 {
			return nil, "", nil, errors.New("the upstream accepted the MCP connection and published no OAuth metadata")
		}
		// MCP 2025-03-26 defines these endpoints for servers issuing a
		// challenge without serving authorization-server metadata.
		base := strings.TrimSuffix(issuer, "/")
		provider = &oauthex.AuthServerMeta{Issuer: issuer, AuthorizationEndpoint: base + "/authorize", TokenEndpoint: base + "/token", RegistrationEndpoint: base + "/register"}
	} else if !slices.Contains(provider.CodeChallengeMethodsSupported, "S256") {
		return nil, "", nil, errors.New("the authorization server does not support S256 PKCE")
	}
	if err := config.ValidateOAuthURL(provider.AuthorizationEndpoint); err != nil {
		return nil, "", nil, fmt.Errorf("invalid authorization endpoint: %w", err)
	}
	if err := config.ValidateOAuthURL(provider.TokenEndpoint); err != nil {
		return nil, "", nil, fmt.Errorf("invalid token endpoint: %w", err)
	}
	return provider, resource, strings.Fields(scope), nil
}

func loginClient(ctx context.Context, client *http.Client, settings *config.OAuth, provider *oauthex.AuthServerMeta, redirect string, registered *oauth2.Config) (*oauth2.Config, error) {
	app := &oauth2.Config{ClientID: settings.ClientID, ClientSecret: settings.ClientSecret, RedirectURL: redirect,
		Endpoint: oauth2.Endpoint{AuthURL: provider.AuthorizationEndpoint, TokenURL: provider.TokenEndpoint}}
	if app.ClientID != "" {
		if strings.TrimSuffix(settings.Issuer, "/") != strings.TrimSuffix(provider.Issuer, "/") {
			return nil, errors.New("the discovered issuer does not match the registered OAuth client")
		}
		methods := provider.TokenEndpointAuthMethodsSupported
		basic, post := slices.Contains(methods, "client_secret_basic"), slices.Contains(methods, "client_secret_post")
		switch {
		case app.ClientSecret == "" || (post && !basic):
			app.Endpoint.AuthStyle = oauth2.AuthStyleInParams
		case basic && !post:
			app.Endpoint.AuthStyle = oauth2.AuthStyleInHeader
		}
		return app, nil
	}
	if registered != nil {
		app.ClientID, app.ClientSecret = registered.ClientID, registered.ClientSecret
		app.Endpoint.AuthStyle = registered.Endpoint.AuthStyle
		return app, nil
	}
	if provider.RegistrationEndpoint == "" {
		return nil, errors.New("configure a registered OAuth client for this upstream")
	}
	if err := config.ValidateOAuthURL(provider.RegistrationEndpoint); err != nil {
		return nil, fmt.Errorf("invalid registration endpoint: %w", err)
	}
	callback, err := url.Parse(redirect)
	if err != nil {
		return nil, err
	}
	applicationType := "web"
	ip, _ := netip.ParseAddr(callback.Hostname())
	if ip.IsLoopback() || strings.EqualFold(callback.Hostname(), "localhost") {
		applicationType = "native"
	}
	reg, err := oauthex.RegisterClient(ctx, provider.RegistrationEndpoint, &oauthex.ClientRegistrationMetadata{
		ClientName: clientName, RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: "none",
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
		ApplicationType: applicationType,
	}, client)
	if err != nil {
		// An unsuccessful registration response can still contain a client secret.
		return nil, errors.New("dynamic registration failed; check the provider's registered client requirements")
	}
	app.ClientID, app.ClientSecret = reg.ClientID, reg.ClientSecret
	switch reg.TokenEndpointAuthMethod {
	case "none", "client_secret_post":
		app.Endpoint.AuthStyle = oauth2.AuthStyleInParams
	case "", "client_secret_basic":
		app.Endpoint.AuthStyle = oauth2.AuthStyleInHeader
	default:
		return nil, errors.New("the OAuth server requires an unsupported token endpoint authentication method")
	}
	return app, nil
}

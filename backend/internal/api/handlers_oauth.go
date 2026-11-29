package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/auth"

	"mcp-foyer/internal/config"
	"mcp-foyer/internal/upstream"
)

const (
	oauthCallback    = APIPrefix + "/oauth/callback"
	loopbackCallback = "http://127.0.0.1:7788" + oauthCallback
	loginLifetime    = 10 * time.Minute
)

type oauthLogins struct {
	mu         sync.Mutex
	pending    map[string]*oauthLogin
	forgetting map[string]bool
	ctx        context.Context
	cancel     context.CancelFunc
}

type oauthLogin struct {
	conn        *upstream.Conn
	ctx         context.Context
	origin      *url.URL
	redirectURI string
	browser     string
	cancel      context.CancelFunc
	ready       chan upstream.AuthorizationPrompt
	code        chan *auth.AuthorizationResult
	done        chan struct{}
	err         error // published by closing done

	// The prompt and claim are guarded by oauthLogins.mu.
	prompt  upstream.AuthorizationPrompt
	claimed bool
}

func newOAuthLogins() *oauthLogins {
	ctx, cancel := context.WithCancel(context.Background())
	return &oauthLogins{
		pending: make(map[string]*oauthLogin), forgetting: make(map[string]bool),
		ctx: ctx, cancel: cancel,
	}
}

// Finish any token exchanges before the gateway closes its upstream sessions.
func (l *oauthLogins) close() {
	l.mu.Lock()
	l.cancel()
	pending := make([]*oauthLogin, 0, len(l.pending))
	for _, login := range l.pending {
		pending = append(pending, login)
	}
	l.mu.Unlock()
	for _, login := range pending {
		<-login.done
	}
}

// A browser supplies its public origin even when TLS terminates at a proxy.
// The proxy must preserve Host. A forwarding header is never a source of
// callback addresses.
func oauthOrigin(r *http.Request) (*url.URL, error) {
	raw := r.Header.Get("Origin")
	u, err := url.Parse(raw)
	if len(r.Header.Values("Origin")) != 1 || err != nil || (u.Scheme != "https" && u.Scheme != "http") ||
		u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(raw, "#") || !sameOAuthOrigin(u, &url.URL{Scheme: u.Scheme, Host: r.Host}) ||
		(r.TLS != nil && u.Scheme != "https") {
		return nil, &Error{Code: CodeForbidden, Message: "use the console's own origin for this authorization request"}
	}
	u.Host = strings.ToLower(u.Host)
	return u, nil
}

// Browsers lowercase DNS names, compress IPv6 addresses and omit default
// ports. A callback still belongs to exactly one scheme and effective port.
func sameOAuthOrigin(a, b *url.URL) bool {
	authority := func(u *url.URL) string {
		host := strings.ToLower(u.Hostname())
		if ip, err := netip.ParseAddr(host); err == nil {
			host = ip.String()
		}
		port := 80
		if u.Scheme == "https" {
			port = 443
		}
		if u.Port() != "" {
			n, err := strconv.ParseUint(u.Port(), 10, 16)
			if err != nil || n == 0 {
				return ""
			}
			port = int(n)
		}
		return net.JoinHostPort(host, strconv.Itoa(port))
	}
	host := authority(a)
	return a.Scheme == b.Scheme && host != "" && host == authority(b)
}

func (l *oauthLogin) matchesRedirect(u *url.URL) bool {
	registered, err := url.Parse(l.redirectURI)
	if err != nil || !sameOAuthOrigin(registered, u) {
		return false
	}
	// A browser's address bar adds a slash to a pathless URL. Preserve all
	// other paths, including escaped separators and trailing slashes.
	path := func(u *url.URL) string {
		if p := u.EscapedPath(); p != "" {
			return p
		}
		return "/"
	}
	return path(registered) == path(u)
}

func (l *oauthLogin) mode() string {
	callback := *l.origin
	callback.Path = oauthCallback
	if l.matchesRedirect(&callback) {
		return "redirect"
	}
	return "paste"
}

func (l *oauthLogin) cookiePrefix() string { return "foyer-oauth-" + l.conn.Name() + "." }
func (l *oauthLogin) cookieName() string   { return l.cookiePrefix() + l.prompt.State }

// Late responses may arrive after a newer sign-in. Each response only
// expires cookies for states it has seen, never one created afterwards.
func (l *oauthLogin) setCookie(c *gin.Context, maxAge int) {
	cookie := &http.Cookie{
		Name: l.cookieName(), Path: APIPrefix + "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: l.origin.Scheme == "https", MaxAge: maxAge,
	}
	if maxAge > 0 {
		for _, old := range c.Request.Cookies() {
			if strings.HasPrefix(old.Name, l.cookiePrefix()) && old.Name != cookie.Name {
				expired := *cookie
				expired.Name, expired.MaxAge = old.Name, -1
				http.SetCookie(c.Writer, &expired)
			}
		}
		cookie.Value = l.browser
	}
	http.SetCookie(c.Writer, cookie)
}

func (a *API) oauthConnection(c *gin.Context) (*upstream.Conn, bool) {
	name, cfg, ok := a.requireServer(c)
	if !ok {
		return nil, false
	}
	if cfg.OAuth == nil {
		fail(c, BadRequest("enable OAuth for this HTTP server first"))
		return nil, false
	}
	if a.opts.Upstreams != nil {
		if conn, exists := a.opts.Upstreams.Get(name); exists {
			return conn, true
		}
	}
	fail(c, Unavailable("the upstream connection manager is unavailable"))
	return nil, false
}

func (a *API) handleOAuthLogin(c *gin.Context) {
	origin, err := oauthOrigin(c.Request)
	if err != nil {
		fail(c, err)
		return
	}
	conn, ok := a.oauthConnection(c)
	if !ok {
		return
	}
	redirect := conn.OAuthRedirectURI()
	if redirect == "" {
		redirect = origin.String() + oauthCallback
		if config.ValidateOAuthURL(redirect) != nil {
			redirect = loopbackCallback
		}
	}
	ctx, cancel := context.WithTimeout(a.logins.ctx, loginLifetime)
	login := &oauthLogin{
		conn: conn, ctx: ctx, origin: origin, redirectURI: redirect,
		browser: rand.Text(), cancel: cancel, ready: make(chan upstream.AuthorizationPrompt),
		code: make(chan *auth.AuthorizationResult, 1), done: make(chan struct{}),
	}
	a.logins.mu.Lock()
	if a.logins.ctx.Err() != nil {
		a.logins.mu.Unlock()
		cancel()
		fail(c, Unavailable("the gateway is shutting down"))
		return
	}
	previous := a.logins.pending[conn.Name()]
	if a.logins.forgetting[conn.Name()] || (previous != nil && previous.claimed) {
		a.logins.mu.Unlock()
		cancel()
		fail(c, Conflict("an authorization change is being completed"))
		return
	}
	if previous != nil {
		previous.cancel()
	}
	a.logins.pending[conn.Name()] = login
	a.logins.mu.Unlock()
	if previous != nil {
		<-previous.done
	}
	go a.runOAuthLogin(login)

	c.Header("Cache-Control", "no-store")
	select {
	case prompt := <-login.ready:
		if config.ValidateOAuthURL(prompt.URL) != nil || prompt.State == "" {
			cancel()
			fail(c, Unavailable("the authorization server supplied an invalid sign-in URL"))
			return
		}
		a.logins.mu.Lock()
		if a.logins.pending[conn.Name()] != login || login.ctx.Err() != nil {
			a.logins.mu.Unlock()
			fail(c, Conflict("the sign-in request ended before the browser opened it"))
			return
		}
		login.prompt = prompt
		a.logins.mu.Unlock()
		login.setCookie(c, int(loginLifetime.Seconds()))
		c.JSON(http.StatusOK, gin.H{"url": prompt.URL, "mode": login.mode(), "redirectUri": redirect})
	case <-login.done:
		fail(c, Unavailable(oauthFailure(login.err)))
	case <-c.Request.Context().Done():
		cancel()
	}
}

func (a *API) runOAuthLogin(login *oauthLogin) {
	defer func() {
		login.cancel()
		a.logins.mu.Lock()
		if a.logins.pending[login.conn.Name()] == login {
			delete(a.logins.pending, login.conn.Name())
		}
		close(login.done)
		a.logins.mu.Unlock()
	}()

	login.err = login.conn.Authorize(login.ctx, login.redirectURI, func(ctx context.Context, prompt upstream.AuthorizationPrompt) (*auth.AuthorizationResult, error) {
		select {
		case login.ready <- prompt:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case result := <-login.code:
			return result, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if login.err != nil {
		return
	}
	login.err = a.opts.Upstreams.ReconnectAuthorized(login.ctx, login.conn)
	a.syncGateway()
}

type oauthResponse struct {
	auth.AuthorizationResult
	denied bool
}

func parseOAuthResponse(query string) (*oauthResponse, error) {
	params, err := url.ParseQuery(query)
	if err != nil {
		return nil, BadRequest("invalid OAuth callback parameters")
	}
	for _, key := range []string{"state", "code", "iss", "error", "error_uri", "error_description"} {
		values, found := params[key]
		if found && (len(values) != 1 || strings.TrimSpace(values[0]) == "" ||
			!utf8.ValidString(values[0]) || strings.ContainsFunc(values[0], unicode.IsControl)) {
			return nil, BadRequest("invalid or repeated OAuth callback parameters")
		}
	}
	if params.Get("state") == "" || params.Has("code") == params.Has("error") ||
		(!params.Has("error") && (params.Has("error_uri") || params.Has("error_description"))) {
		return nil, BadRequest("the callback must contain state and an authorization code or provider error")
	}
	return &oauthResponse{
		AuthorizationResult: auth.AuthorizationResult{State: params.Get("state"), Code: params.Get("code"), Iss: params.Get("iss")},
		denied:              params.Has("error"),
	}, nil
}

func (response *oauthResponse) validIssuer(prompt upstream.AuthorizationPrompt) bool {
	if response.Iss != "" {
		return response.Iss == prompt.Issuer
	}
	return response.denied || !prompt.RequireIssuer
}

// claim verifies every browser and callback binding before consuming state.
// A native redirect carries the state but no upstream name. A paste or cancel
// request names the upstream explicitly.
func (l *oauthLogins) claim(r *http.Request, name, state string, cancel bool, matches func(*oauthLogin) bool) (*oauthLogin, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	login := l.pending[name]
	if name == "" {
		for _, pending := range l.pending {
			if pending.prompt.State == state {
				login = pending
				break
			}
		}
	}
	if login == nil || login.ctx.Err() != nil {
		if cancel {
			return nil, nil
		}
		return nil, BadRequest("the sign-in request expired or has already been used")
	}
	cookies := r.CookiesNamed(login.cookieName())
	if state == "" || login.prompt.State != state || len(cookies) != 1 ||
		subtle.ConstantTimeCompare([]byte(cookies[0].Value), []byte(login.browser)) != 1 || !matches(login) {
		return nil, BadRequest("the callback does not match this browser's sign-in request")
	}
	if login.claimed {
		if cancel {
			return nil, nil
		}
		return nil, BadRequest("the sign-in request has already been used")
	}
	login.claimed = true
	return login, nil
}

func (a *API) handleOAuthCallback(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	response, err := parseOAuthResponse(c.Request.URL.RawQuery)
	if err != nil {
		fail(c, err)
		return
	}
	login, err := a.logins.claim(c.Request, "", response.State, false, func(l *oauthLogin) bool {
		return l.mode() == "redirect" && sameOAuthOrigin(l.origin, &url.URL{Scheme: l.origin.Scheme, Host: c.Request.Host}) &&
			(c.Request.TLS == nil || l.origin.Scheme == "https") && c.Request.URL.EscapedPath() == oauthCallback && response.validIssuer(l.prompt)
	})
	if err != nil {
		fail(c, err)
		return
	}
	a.finishOAuth(c, login, response)
}

// A callback body has one string member. Reading its structure with the
// JSON decoder also rejects duplicate keys and trailing documents.
func oauthBodyValue(c *gin.Context, key string) (string, error) {
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBody))
	invalid := BadRequest("expected a JSON object containing a single " + key + " string")
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return "", invalid
	}
	member, err := decoder.Token()
	var value string
	if err != nil || member != key || decoder.Decode(&value) != nil || value == "" {
		return "", invalid
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return "", invalid
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return "", invalid
	}
	return value, nil
}

func (a *API) handlePastedOAuthCallback(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	origin, err := oauthOrigin(c.Request)
	if err != nil {
		fail(c, err)
		return
	}
	raw, err := oauthBodyValue(c, "callbackUrl")
	if err != nil {
		fail(c, err)
		return
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil || u.Opaque != "" ||
		strings.Contains(raw, "#") || strings.ContainsFunc(raw, unicode.IsSpace) {
		fail(c, BadRequest("paste the complete callback URL from the browser address bar"))
		return
	}
	response, err := parseOAuthResponse(u.RawQuery)
	if err != nil {
		fail(c, err)
		return
	}
	login, err := a.logins.claim(c.Request, c.Param("name"), response.State, false, func(l *oauthLogin) bool {
		return l.mode() == "paste" && sameOAuthOrigin(l.origin, origin) && response.validIssuer(l.prompt) && l.matchesRedirect(u)
	})
	if err != nil {
		fail(c, err)
		return
	}
	a.finishOAuth(c, login, response)
}

func (a *API) finishOAuth(c *gin.Context, login *oauthLogin, response *oauthResponse) {
	login.setCookie(c, -1)
	status := "authorized"
	page := "/servers/" + login.conn.Name() + "/overview"
	if response.denied {
		login.cancel()
		<-login.done
		status, page = "denied", page+"?oauth=denied"
	} else {
		login.code <- &response.AuthorizationResult
		select {
		case <-login.done:
			if login.err != nil {
				fail(c, Unavailable(oauthFailure(login.err)))
				return
			}
		case <-c.Request.Context().Done():
			return
		}
	}
	if login.mode() == "paste" {
		c.JSON(http.StatusOK, gin.H{"status": status})
		return
	}
	c.Redirect(http.StatusSeeOther, page)
}

func (a *API) handleCancelOAuth(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	origin, err := oauthOrigin(c.Request)
	if err != nil {
		fail(c, err)
		return
	}
	state, err := oauthBodyValue(c, "state")
	if err != nil {
		fail(c, err)
		return
	}
	login, err := a.logins.claim(c.Request, c.Param("name"), state, true, func(l *oauthLogin) bool {
		return sameOAuthOrigin(l.origin, origin)
	})
	if err != nil {
		fail(c, err)
		return
	}
	if login != nil {
		login.cancel()
		<-login.done
		login.setCookie(c, -1)
	}
	c.Status(http.StatusNoContent)
}

func (a *API) handleForgetOAuth(c *gin.Context) {
	if _, err := oauthOrigin(c.Request); err != nil {
		fail(c, err)
		return
	}
	conn, ok := a.oauthConnection(c)
	if !ok {
		return
	}
	a.logins.mu.Lock()
	if a.logins.forgetting[conn.Name()] {
		a.logins.mu.Unlock()
		fail(c, Conflict("this authorization is already being removed"))
		return
	}
	a.logins.forgetting[conn.Name()] = true
	defer func() {
		a.logins.mu.Lock()
		delete(a.logins.forgetting, conn.Name())
		a.logins.mu.Unlock()
	}()
	login := a.logins.pending[conn.Name()]
	if login != nil {
		login.claimed = true
		login.cancel()
	}
	a.logins.mu.Unlock()
	if login != nil {
		<-login.done
	}
	if err := a.opts.Upstreams.ForgetAuthorization(conn); err != nil {
		fail(c, Internal("could not remove the saved authorization", err))
		return
	}
	a.syncGateway()
	c.Status(http.StatusNoContent)
}

func oauthFailure(err error) string {
	if err == nil {
		return "the sign-in request ended before the browser could complete it"
	}
	return "upstream authorization failed: " + err.Error()
}

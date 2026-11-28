package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/auth"

	"mcp-foyer/internal/config"
	"mcp-foyer/internal/upstream"
)

const (
	oauthCallback = APIPrefix + "/oauth/callback"
	loginLifetime = 10 * time.Minute
)

type oauthLogins struct {
	mu         sync.Mutex
	pending    map[string]*oauthLogin
	forgetting map[string]bool
	ctx        context.Context
	cancel     context.CancelFunc
}

type oauthLogin struct {
	conn    *upstream.Conn
	browser string
	cancel  context.CancelFunc
	ready   chan string
	code    chan *auth.AuthorizationResult
	done    chan struct{}
	err     error // published by closing done

	// Both are guarded by oauthLogins.mu.
	state   string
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
	if err != nil || config.ValidateOAuthURL(raw) != nil || u.Path != "" || u.RawQuery != "" ||
		u.ForceQuery || !strings.EqualFold(u.Host, r.Host) || (r.TLS != nil && u.Scheme != "https") {
		return nil, &Error{Code: CodeForbidden, Message: "open the console over HTTPS or loopback HTTP and use its own origin"}
	}
	return u, nil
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
	ctx, cancel := context.WithTimeout(a.logins.ctx, loginLifetime)
	login := &oauthLogin{
		conn: conn, browser: rand.Text(), cancel: cancel, ready: make(chan string),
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
	go a.runOAuthLogin(ctx, login, origin.String()+oauthCallback)

	c.Header("Cache-Control", "no-store")
	select {
	case target := <-login.ready:
		u, err := url.Parse(target)
		if err != nil || config.ValidateOAuthURL(target) != nil || u.Query().Get("state") == "" {
			cancel()
			fail(c, Unavailable("the authorization server supplied an invalid sign-in URL"))
			return
		}
		state := u.Query().Get("state")
		a.logins.mu.Lock()
		login.state = state
		a.logins.mu.Unlock()
		http.SetCookie(c.Writer, &http.Cookie{
			Name: "foyer-oauth-" + state, Value: conn.Name() + "." + login.browser,
			Path: oauthCallback, HttpOnly: true, SameSite: http.SameSiteLaxMode,
			Secure: origin.Scheme == "https", MaxAge: int(loginLifetime.Seconds()),
		})
		c.JSON(http.StatusOK, gin.H{"url": target})
	case <-login.done:
		fail(c, Unavailable(oauthFailure(login.err)))
	case <-c.Request.Context().Done():
		cancel()
	}
}

func (a *API) runOAuthLogin(ctx context.Context, login *oauthLogin, redirect string) {
	defer func() {
		login.cancel()
		a.logins.mu.Lock()
		if a.logins.pending[login.conn.Name()] == login {
			delete(a.logins.pending, login.conn.Name())
		}
		close(login.done)
		a.logins.mu.Unlock()
	}()

	login.err = login.conn.Authorize(ctx, redirect, func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
		select {
		case login.ready <- args.URL:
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
	login.err = a.opts.Upstreams.ReconnectAuthorized(ctx, login.conn)
	a.syncGateway()
}

// A cookie scoped to this callback binds the OAuth state to the browser
// that started the flow. Independent cookies allow multiple upstreams
// to be authorized in different tabs.
func (a *API) handleOAuthCallback(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	state := c.Query("state")
	cookie, err := c.Request.Cookie("foyer-oauth-" + state)
	if err != nil || state == "" {
		fail(c, BadRequest("return to the server in the console and start sign-in again"))
		return
	}
	name, browser, _ := strings.Cut(cookie.Value, ".")
	a.logins.mu.Lock()
	login := a.logins.pending[name]
	if login == nil || login.claimed || login.state != state ||
		subtle.ConstantTimeCompare([]byte(browser), []byte(login.browser)) != 1 {
		a.logins.mu.Unlock()
		fail(c, BadRequest("the sign-in request expired or has already been used"))
		return
	}
	login.claimed = true
	a.logins.mu.Unlock()
	http.SetCookie(c.Writer, &http.Cookie{Name: cookie.Name, Path: oauthCallback, MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	if c.Query("error") != "" || c.Query("code") == "" {
		login.cancel()
		<-login.done
		c.Redirect(http.StatusSeeOther, "/servers/"+name+"/overview?oauth=denied")
		return
	}
	login.code <- &auth.AuthorizationResult{Code: c.Query("code"), State: state, Iss: c.Query("iss")}
	select {
	case <-login.done:
		if login.err != nil {
			fail(c, Unavailable(oauthFailure(login.err)))
			return
		}
		c.Redirect(http.StatusSeeOther, "/servers/"+name+"/overview")
	case <-c.Request.Context().Done():
	}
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

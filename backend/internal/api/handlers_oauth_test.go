package api

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"mcp-foyer/internal/config"
	"mcp-foyer/internal/upstream"
)

func TestOAuthUsesTheBrowserOriginAndIgnoresForwardingHeaders(t *testing.T) {
	for _, tc := range []struct {
		address, origin, want string
	}{
		{"http://foyer.example:7788", "http://foyer.example:7788", "http://foyer.example:7788"},
		// An HTTPS reverse proxy preserves the Host header on its HTTP connection.
		{"http://foyer.example", "https://foyer.example", "https://foyer.example"},
		{"https://foyer.example", "http://foyer.example", ""},
		{"http://foyer.example:7788", "http://foyer.example:8877", ""},
		{"http://foyer.example", "http://user@foyer.example", ""},
		{"http://foyer.example", "http://foyer.example#", ""},
		{"http://foyer.example", "http://foyer.example/path", ""},
		{"http://foyer.example", "http://other.example", ""},
		{"http://foyer.example", "", ""},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.address+"/api/servers/notes/oauth/login", nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", "other.example")
		req.Header.Set("Origin", tc.origin)
		origin, err := oauthOrigin(req)
		if tc.want == "" {
			if err == nil {
				t.Errorf("accepted origin %q at %s", tc.origin, tc.address)
			}
		} else if err != nil || origin.String() != tc.want {
			t.Errorf("origin at %s = %v, %v; want %s", tc.address, origin, err, tc.want)
		}
	}
}

func TestBrowserNormalizedCallbacksKeepTheirRegisteredAuthorityAndExactPath(t *testing.T) {
	for _, tc := range []struct {
		registered, pasted string
		want               bool
	}{
		{"http://LOCALHOST:80", "http://localhost/", true},
		{"http://[0:0:0:0:0:0:0:1]:80/sign-in", "http://[::1]/sign-in", true},
		{"http://localhost:07788/sign-in", "http://localhost:7788/sign-in", true},
		{"http://localhost:7788/sign-in", "http://localhost/sign-in", false},
		{"http://localhost/sign-in", "https://localhost/sign-in", false},
		{"http://localhost/sign-in", "http://127.0.0.1/sign-in", false},
		{"http://localhost/sign-in", "http://localhost/sign-in/", false},
		{"http://localhost/sign-in", "http://localhost/%73ign-in", false},
		{"http://localhost/tools/sign-in", "http://localhost/tools%2Fsign-in", false},
	} {
		login := &oauthLogin{redirectURI: tc.registered}
		u, err := url.Parse(tc.pasted)
		if err != nil {
			t.Fatal(err)
		}
		if got := login.matchesRedirect(u); got != tc.want {
			t.Errorf("registered %s accepted %s = %v, want %v", tc.registered, tc.pasted, got, tc.want)
		}
	}
}

func TestTheConsoleRedirectsDirectlyWhenItServesTheRegisteredCallback(t *testing.T) {
	for _, tc := range []struct{ origin, redirect, want string }{
		{"https://console.example", "https://console.example/api/oauth/callback", "redirect"},
		{"http://127.0.0.1:7788", loopbackCallback, "redirect"},
		{"http://localhost", "http://LOCALHOST:80/api/oauth/callback", "redirect"},
		{"http://console.example", loopbackCallback, "paste"},
		{"https://console.example", "http://localhost:7788/sign-in", "paste"},
		{"http://localhost", "http://localhost:80/another/callback", "paste"},
	} {
		origin, _ := url.Parse(tc.origin)
		login := &oauthLogin{origin: origin, redirectURI: tc.redirect}
		if got := login.mode(); got != tc.want {
			t.Errorf("console %s with redirect %s returned %s, want %s", tc.origin, tc.redirect, got, tc.want)
		}
	}
}

func TestOverlappingBrowserResponsesKeepTheCurrentCookieAndClearSupersededSignIns(t *testing.T) {
	origin, _ := url.Parse("https://console.example")
	endpoint, _ := url.Parse("https://console.example/api/servers/notes/oauth/login")
	conn := upstream.New("notes", config.MCPServer{}, "test", upstream.Deps{})
	cookies := func(state string, age int, incoming []*http.Cookie) []*http.Cookie {
		t.Helper()
		login := &oauthLogin{
			conn: conn, origin: origin, browser: "browser-" + state,
			prompt: upstream.AuthorizationPrompt{State: state},
		}
		response := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(response)
		c.Request = httptest.NewRequest(http.MethodPost, endpoint.String(), nil)
		for _, cookie := range incoming {
			c.Request.AddCookie(cookie)
		}
		login.setCookie(c, age)
		c.Writer.WriteHeaderNow()
		return response.Result().Cookies()
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Two tabs start before either response arrives. The older start
	// and its eventual completion both reach the browser last.
	jar.SetCookies(endpoint, cookies("current", 600, nil))
	jar.SetCookies(endpoint, cookies("earlier", 600, nil))
	jar.SetCookies(endpoint, cookies("earlier", -1, nil))
	current := jar.Cookies(endpoint)
	if len(current) != 1 || current[0].Value != "browser-current" {
		t.Fatalf("a delayed response changed the current cookie at %s: %v", endpoint, current)
	}
	for _, state := range []string{"next", "again", "latest"} {
		jar.SetCookies(endpoint, cookies(state, 600, jar.Cookies(endpoint)))
		remaining := jar.Cookies(endpoint)
		if len(remaining) != 1 || remaining[0].Value != "browser-"+state {
			t.Fatal("sequential restarts accumulated browser cookies")
		}
	}
}

func TestOAuthResponsesRejectAmbiguousOrMalformedParametersWithoutEchoingTheirValues(t *testing.T) {
	const secret = "private-code"
	for _, query := range []string{
		"state=s", "state=&code=" + secret, "state=s&code=", "code=" + secret,
		"state=s&code=" + secret + "&error=access_denied",
		"state=s&code=" + secret + "&error_description=canceled",
		"state=s&code=" + secret + "&s%74ate=s",
		"state=s&code=" + secret + "&code=" + secret,
		"state=s&code=" + secret + "&iss=one&iss=two",
		"state=s&code=" + secret + "&iss=",
		"state=s&code=" + secret + "%FF",
		"state=s&code=" + secret + "%0D",
		"state=s&code=" + secret + "%GG",
	} {
		_, err := parseOAuthResponse(query)
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("invalid callback was accepted or disclosed the authorization code")
		}
	}
	response, err := parseOAuthResponse("state=s&code=completed%2Bcode&iss=https%3A%2F%2Fissuer.example")
	if err != nil || response.State != "s" || response.Code != "completed+code" || response.Iss != "https://issuer.example" || response.denied {
		t.Fatal("a valid authorization response was not decoded")
	}
	response, err = parseOAuthResponse("state=s&error=access_denied&error_description=user+canceled")
	if err != nil || !response.denied {
		t.Fatal("a provider denial was not recognized")
	}
}

func TestCallbackAndCancellationBodiesAcceptExactlyOneStringValue(t *testing.T) {
	for _, key := range []string{"callbackUrl", "state"} {
		one := `"` + key + `":"private-value"`
		for _, document := range []string{
			"{" + one + "}", "{" + one + "," + one + "}", "{" + one + "}{}", "[]",
			`{"private-value":true}`, `{"` + key + `":null}`, `{"` + key + `":""}`,
		} {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/api/servers/notes/oauth/callback", strings.NewReader(document))
			value, err := oauthBodyValue(c, key)
			if document == "{"+one+"}" {
				if err != nil || value != "private-value" {
					t.Error("valid " + key + " was not accepted")
				}
			} else if err == nil || strings.Contains(err.Error(), "private-value") {
				t.Error("malformed " + key + " was accepted or disclosed its value")
			}
		}
	}
}

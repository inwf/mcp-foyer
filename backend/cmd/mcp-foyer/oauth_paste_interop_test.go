package main

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
)

// The browser visits a non-loopback HTTP origin through a real local proxy.
// The upstream sees the original Host. Both console addresses are proxied
// locally, and the provider is reached on its own loopback listener.
func publicHTTPConsole(t *testing.T, gateway string) (string, *http.Client) {
	t.Helper()
	const host = "console.example.test"
	target, err := url.Parse(gateway)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(httputil.NewSingleHostReverseProxy(target))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if req.URL.Hostname() == host {
			return proxyURL, nil
		}
		return nil, nil
	}
	t.Cleanup(transport.CloseIdleConnections)
	return "http://" + host, &http.Client{Transport: transport}
}

func authorizeByPasting(t *testing.T, client *http.Client, console, issuer, redirect string, testRejections bool) {
	t.Helper()
	const callbackPath = "/api/servers/notes/oauth/callback"
	endpoint, err := url.Parse(console + callbackPath)
	if err != nil {
		t.Fatal(err)
	}
	startLogin := func() (*http.Client, browserSignIn) {
		t.Helper()
		browser := signInBrowser(t, client, issuer)
		start := startBrowserSignIn(t, browser, console)
		if start.Mode != "paste" || start.RedirectURI != redirect {
			t.Fatalf("HTTP console offered mode %q with redirect %q, expected paste with %q", start.Mode, start.RedirectURI, redirect)
		}
		return browser, start
	}
	postCallback := func(browser *http.Client, origin string, callback *url.URL, status int, want string) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"callbackUrl": callback.String()})
		if err != nil {
			t.Fatal(err)
		}
		response := sendManagementRequest(t, browser, http.MethodPost, origin, callbackPath, string(body), status)
		defer response.Body.Close()
		if want != "" {
			var result struct{ Status string }
			if err := json.NewDecoder(response.Body).Decode(&result); err != nil || result.Status != want {
				t.Fatalf("pasting returned status %q, want %q: %v", result.Status, want, err)
			}
		}
	}
	if testRejections {
		browser, start := startLogin()
		unsubmitted, _ := visitConsent(t, browser, issuer, start, "owner", false)
		cookies := browser.Jar.Cookies(endpoint)
		cancelPasteSignIn(t, browser, client, console, start)
		browser.Jar.SetCookies(endpoint, cookies)
		postCallback(browser, console, unsubmitted, http.StatusBadRequest, "")

		browser, start = startLogin()
		refused, _ := visitConsent(t, browser, issuer, start, "owner", true)
		if refused.Query().Get("error") != "access_denied" {
			t.Fatal("the authorization server did not return the user's consent denial")
		}
		postCallback(browser, console, refused, http.StatusOK, "denied")
		postCallback(browser, console, refused, http.StatusBadRequest, "")
	}

	browser, start := startLogin()
	callback, _ := visitConsent(t, browser, issuer, start, "owner", false)
	query := callback.Query()
	if query.Get("code") == "" || query.Get("state") == "" {
		t.Fatal("the authorization server did not issue a code and state")
	}
	// Holding the provider's complete redirect is insufficient to finish
	// the operation without the browser and origin that started it.
	postCallback(client, console, callback, http.StatusBadRequest, "")
	if testRejections {
		// Cookies are shared across these ports. The console origin must
		// still match the pending request when the server receives the POST.
		postCallback(browser, console+":8080", callback, http.StatusBadRequest, "")
		wrongState := *callback
		q := wrongState.Query()
		q.Set("state", rand.Text())
		wrongState.RawQuery = q.Encode()
		postCallback(browser, console, &wrongState, http.StatusBadRequest, "")
		for _, key := range []string{"code", "state", "iss"} {
			duplicate := *callback
			q := duplicate.Query()
			q[key] = []string{q.Get(key), q.Get(key)}
			duplicate.RawQuery = q.Encode()
			postCallback(browser, console, &duplicate, http.StatusBadRequest, "")
		}
	}
	wrongAddress := *callback
	wrongAddress.Host = "127.0.0.1:65535"
	postCallback(browser, console, &wrongAddress, http.StatusBadRequest, "")
	wrongPath := *callback
	wrongPath.Path += "/other"
	postCallback(browser, console, &wrongPath, http.StatusBadRequest, "")

	originalCookies := browser.Jar.Cookies(endpoint)
	postCallback(browser, console, callback, http.StatusOK, "authorized")
	browser.Jar.SetCookies(endpoint, originalCookies)
	postCallback(browser, console, callback, http.StatusBadRequest, "")
}

func cancelPasteSignIn(t *testing.T, browser, other *http.Client, console string, start browserSignIn) {
	t.Helper()
	const path = "/api/servers/notes/oauth/cancel"
	consent, err := url.Parse(start.URL)
	if err != nil || consent.Query().Get("state") == "" {
		t.Fatal("the authorization URL has no state")
	}
	cancel := func(client *http.Client, state string, want int) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"state": state})
		if err != nil {
			t.Fatal(err)
		}
		sendManagementRequest(t, client, http.MethodPost, console, path, string(body), want).Body.Close()
	}
	state := consent.Query().Get("state")
	cancel(other, state, http.StatusBadRequest)
	cancel(browser, rand.Text(), http.StatusBadRequest)
	cancel(browser, state, http.StatusNoContent)
	cancel(browser, state, http.StatusNoContent)
}

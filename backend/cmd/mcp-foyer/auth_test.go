package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"mcp-foyer/internal/access"
)

func TestAgentTokensProtectMCPSessionsAndTheManagementConsoleOpensWithoutCredentials(t *testing.T) {
	file := filepath.Join(t.TempDir(), "access.json")
	if err := os.WriteFile(file, []byte(`{"agents":{"one":"first-token","two":"second-token"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(access.FileEnv, file)
	addr, stop := commandServing(t, "serve", "--data-dir", isolated(t), "--port", "0")
	defer stop()
	base := "http://" + addr

	request := func(method, path, authorization, session, body, origin string, status int) http.Header {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
			req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != status {
			t.Fatalf("%s %s: status = %d, want %d", method, path, response.StatusCode, status)
		}
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatal(err)
		}
		return response.Header
	}

	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"client","version":"1"}}}`
	const list = `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
	const first, second = "Bearer first-token", "Bearer second-token"

	for _, method := range []string{"POST", "GET", "DELETE"} {
		headers := request(method, "/mcp", "", "", "", "", 401)
		if !strings.HasPrefix(headers.Get("WWW-Authenticate"), "Bearer") {
			t.Fatal("missing bearer challenge for " + method)
		}
	}
	request("POST", "/mcp", "Bearer unknown", "", initialize, "", 401)
	request("POST", "/mcp", "", "", initialize, "https://elsewhere.example", 401)
	sid1 := request("POST", "/mcp", first, "", initialize, "", 200).Get("Mcp-Session-Id")
	sid2 := request("POST", "/mcp", second, "", initialize, "", 200).Get("Mcp-Session-Id")
	if sid1 == "" || sid2 == "" || sid1 == sid2 {
		t.Fatal("clients did not receive separate session identifiers")
	}
	// Knowing a session ID must not authorize reading, using or closing it.
	for _, method := range []string{"GET", "POST", "DELETE"} {
		request(method, "/mcp", second, sid1, list, "", 403)
	}
	request("POST", "/mcp", first, sid1, list, "", 200)
	request("POST", "/mcp", second, sid2, list, "", 200)
	request("DELETE", "/mcp", first, sid1, "", "", 204)
	request("DELETE", "/mcp", second, sid2, "", "", 204)

	for _, path := range []string{"/api/health", "/api/config/export?secrets=true", "/api/gateway/sessions"} {
		request("GET", path, "", "", "", "", 200)
	}
	if webUI() != nil {
		for _, path := range []string{"/", "/servers"} {
			headers := request("GET", path, "", "", "", "", 200)
			if !strings.HasPrefix(headers.Get("Content-Type"), "text/html") {
				t.Fatal("expected the management website at " + path)
			}
		}
	}
	request("POST", "/api/gateway/tools/list_servers/call", "", "", "{}", base, 200)
	request("POST", "/api/gateway/tools/list_servers/call", "", "", "{}", "https://elsewhere.example", 403)
	ws := "ws://" + addr + "/ws"
	conn, _, err := websocket.DefaultDialer.DialContext(t.Context(), ws, http.Header{"Origin": {base}})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	_, resp, err := websocket.DefaultDialer.DialContext(t.Context(), ws, http.Header{"Origin": {"https://elsewhere.example"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin WebSocket returned %v, %v", resp, err)
	}
	resp.Body.Close()

	// The CLI can live on a different machine from the Agent credential file.
	t.Setenv(access.FileEnv, filepath.Join(t.TempDir(), "unavailable.json"))
	if code, output, stderr := execute(t, "status", "--health-only", "--address", addr); code != 0 || strings.TrimSpace(output) != "ok" {
		t.Fatalf("health check returned %d, %q: %s", code, output, stderr)
	}
}

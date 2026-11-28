package api

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/auth"

	"mcp-foyer/internal/access"
)

func requireAgent(credentials *access.Credentials, handler http.Handler) http.Handler {
	verifier := func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		name, valid := credentials.Agent(token)
		if !valid {
			return nil, auth.ErrInvalidToken
		}
		// The SDK binds stateful sessions to UserID on every HTTP method.
		return &auth.TokenInfo{UserID: name, Scopes: []string{"mcp"}}, nil
	}
	return auth.RequireBearerToken(verifier, &auth.RequireBearerTokenOptions{
		AllowMissingExpiration: true,
		Scopes:                 []string{"mcp"},
	})(handler)
}

func requireAdministrator(credentials *access.Credentials) gin.HandlerFunc {
	protection := http.NewCrossOriginProtection()
	return func(c *gin.Context) {
		if c.Request.URL.Path == MCPPath {
			c.Next()
			return
		}
		user, password, ok := c.Request.BasicAuth()
		if !ok || !credentials.VerifyAdmin(user, password) {
			c.Header("WWW-Authenticate", `Basic realm="MCP Foyer", charset="UTF-8"`)
			fail(c, &Error{Code: CodeUnauthorized, Message: "administrator credentials required"})
			return
		}
		// Browsers replay Basic credentials automatically on cross-site forms.
		if err := protection.Check(c.Request); err != nil {
			fail(c, &Error{Code: CodeForbidden, Message: "cross-origin management request rejected"})
			return
		}
		c.Next()
	}
}

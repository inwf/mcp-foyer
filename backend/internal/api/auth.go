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

func managementOriginMiddleware() gin.HandlerFunc {
	protection := http.NewCrossOriginProtection()
	return func(c *gin.Context) {
		if err := protection.Check(c.Request); err != nil {
			fail(c, &Error{Code: CodeForbidden, Message: "cross-origin management request rejected"})
			return
		}
		c.Next()
	}
}

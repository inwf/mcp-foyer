package access_test

import (
	"os"
	"path/filepath"
	"testing"

	"mcp-foyer/internal/access"
)

func TestAnExplicitButUnusableCredentialFileCannotStartAnOpenGateway(t *testing.T) {
	for _, document := range []string{
		"",
		`null`,
		`{"adminPassword":"secret","agents":{}} {}`,
		`{"adminPassword":"","agents":{"one":"secret"}}`,
		`{"adminPassword":"secret","agent":{}}`,
		`{"adminPassword":"secret","agents":{"one":"secret"}}`,
		`{"adminPassword":"secret","agents":{"one":"token","two":"token"}}`,
		`{"adminPassword":"secret","agents":{"one":"two words"}}`,
	} {
		path := filepath.Join(t.TempDir(), "access.json")
		if err := os.WriteFile(path, []byte(document), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(access.FileEnv, path)
		if _, err := access.Load(); err == nil {
			t.Errorf("accepted invalid credentials: %s", document)
		}
	}
	t.Setenv(access.FileEnv, "")
	if _, err := access.Load(); err == nil {
		t.Error("an empty credential path disabled authentication")
	}
}

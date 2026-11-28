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
		`{}`,
		`{"agents":{}} {}`,
		`{"agent":{}}`,
		`{"agents":{},"unknown":"secret"}`,
		`{"agents":null}`,
		`{"agents":{"one":"token","two":"token"}}`,
		`{"agents":{"one":"two words"}}`,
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

func TestAgentTokensWorkInNewAndExistingCredentialFiles(t *testing.T) {
	for _, document := range []string{
		`{"agents":{"editor":"editor-token"}}`,
		`{"adminPassword":"obsolete","agents":{"editor":"editor-token"}}`,
	} {
		path := filepath.Join(t.TempDir(), "access.json")
		if err := os.WriteFile(path, []byte(document), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(access.FileEnv, path)
		credentials, err := access.Load()
		if err != nil {
			t.Fatal(err)
		}
		if name, valid := credentials.Agent("editor-token"); !valid || name != "editor" {
			t.Error("the configured editor token was not recognized")
		}
		if _, valid := credentials.Agent("obsolete"); valid {
			t.Error("an unregistered Agent token was accepted")
		}
	}
}

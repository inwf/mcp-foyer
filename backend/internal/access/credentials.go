// Package access loads the local administrator and Agent credentials.
package access

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const FileEnv = "MCP_FOYER_AUTH_FILE"

// Credentials lives outside the editable gateway configuration so an export
// or a configuration update cannot disclose or replace an access token.
type Credentials struct {
	admin      string
	adminHash  [sha256.Size]byte
	agentNames map[[sha256.Size]byte]string
}

// Load returns nil when the operator has not enabled authentication.
func Load() (*Credentials, error) {
	path, enabled := os.LookupEnv(FileEnv)
	if !enabled {
		return nil, nil
	}
	if path == "" {
		return nil, fmt.Errorf("%s requires a credential file path", FileEnv)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", FileEnv, err)
	}

	var file struct {
		AdminPassword string            `json:"adminPassword"`
		Agents        map[string]string `json:"agents"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if !json.Valid(raw) || decoder.Decode(&file) != nil {
		// Decoder errors can contain fragments of a credential.
		return nil, errors.New("the credential file must be a JSON object containing adminPassword and agents")
	}
	if strings.TrimSpace(file.AdminPassword) == "" || file.Agents == nil {
		return nil, errors.New("the credential file needs an adminPassword and an agents object")
	}
	credentials := &Credentials{
		admin:      file.AdminPassword,
		adminHash:  sha256.Sum256([]byte(file.AdminPassword)),
		agentNames: make(map[[sha256.Size]byte]string, len(file.Agents)),
	}
	for name, token := range file.Agents {
		if strings.TrimSpace(name) == "" || !bearerToken.MatchString(token) {
			return nil, errors.New("each agent needs a name and an RFC 6750 bearer token")
		}
		digest := sha256.Sum256([]byte(token))
		if _, duplicate := credentials.agentNames[digest]; duplicate || digest == credentials.adminHash {
			return nil, errors.New("each credential in the access file must be unique")
		}
		credentials.agentNames[digest] = name
	}
	return credentials, nil
}

// RFC 6750 section 2.1 defines the credentials that fit in a Bearer header.
var bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

const AdminUser = "admin"

func (c *Credentials) VerifyAdmin(user, password string) bool {
	digest := sha256.Sum256([]byte(password))
	return user == AdminUser && subtle.ConstantTimeCompare(digest[:], c.adminHash[:]) == 1
}

func (c *Credentials) AdminPassword() string { return c.admin }

func (c *Credentials) Agent(token string) (name string, ok bool) {
	name, ok = c.agentNames[sha256.Sum256([]byte(token))]
	return name, ok
}

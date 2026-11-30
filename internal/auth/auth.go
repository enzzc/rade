// Package auth decides who may pull and push which repositories.
//
// Users and rights live in auth.json in the bucket:
//
//	{
//	  "anonymous": {"pull": ["public/*"]},
//	  "users": {
//	    "ci":     {"token_sha256": "<hex>", "push": ["*"]},
//	    "server": {"token_sha256": "<hex>", "pull": ["*"]}
//	  }
//	}
//
// A pattern is "*" (every repository), "name/*" (everything under name/,
// at any depth) or an exact repository name. Push includes pull and
// delete. Anonymous clients can only pull.
//
// Clients log in with a user name and a random token; auth.json keeps the
// token's SHA-256. Tokens are long random strings, so a fast hash is as
// safe as a slow one would be for a human password.
package auth

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Actions a token can grant on a repository.
const (
	Pull   = "pull"
	Push   = "push"
	Delete = "delete"
)

// Config is the parsed auth.json.
type Config struct {
	Anonymous Rights          `json:"anonymous"`
	Users     map[string]User `json:"users"`
}

// Rights lists the repository patterns one may pull from and push to.
type Rights struct {
	Pull []string `json:"pull,omitempty"`
	Push []string `json:"push,omitempty"`
}

// User is one entry of auth.json's users.
type User struct {
	TokenSHA256 string `json:"token_sha256"`
	Rights
}

// Parse reads and checks auth.json.
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("auth.json: %w", err)
	}
	if dec.More() {
		return nil, errors.New("auth.json: data after the JSON object")
	}
	if len(c.Anonymous.Push) > 0 {
		return nil, errors.New("auth.json: anonymous clients cannot push")
	}
	if err := checkPatterns("anonymous", c.Anonymous); err != nil {
		return nil, err
	}
	for name, u := range c.Users {
		if name == "" || strings.ContainsAny(name, ": \t\r\n") {
			return nil, fmt.Errorf("auth.json: invalid user name %q", name)
		}
		if b, err := hex.DecodeString(u.TokenSHA256); err != nil || len(b) != sha256.Size {
			return nil, fmt.Errorf("auth.json: user %s: token_sha256 must be 64 hex digits", name)
		}
		if err := checkPatterns("user "+name, u.Rights); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func checkPatterns(who string, r Rights) error {
	for _, p := range slices.Concat(r.Pull, r.Push) {
		name := strings.TrimSuffix(p, "/*")
		if p != "*" && !ValidName(name) {
			return fmt.Errorf("auth.json: %s: invalid repository pattern %q", who, p)
		}
	}
	return nil
}

// Authenticate reports whether token is user's.
func (c *Config) Authenticate(user, token string) bool {
	u, ok := c.Users[user]
	if !ok || token == "" {
		// Hash anyway so unknown users take as long as known ones.
		_ = HashToken(token)
		return false
	}
	return subtle.ConstantTimeCompare([]byte(HashToken(token)), []byte(strings.ToLower(u.TokenSHA256))) == 1
}

// Allowed returns the actions user (empty for an anonymous client) may
// take on repo, in the order Pull, Push, Delete.
func (c *Config) Allowed(user, repo string) []string {
	r := c.Anonymous
	if user != "" {
		u, ok := c.Users[user]
		if !ok {
			return nil
		}
		r = u.Rights
	}
	switch {
	case user != "" && matchAny(r.Push, repo):
		return []string{Pull, Push, Delete}
	case matchAny(r.Pull, repo):
		return []string{Pull}
	}
	return nil
}

func matchAny(patterns []string, repo string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return Match(p, repo) })
}

// Match reports whether repository pattern p covers repo.
func Match(p, repo string) bool {
	if p == "*" {
		return true
	}
	if prefix, ok := strings.CutSuffix(p, "/*"); ok {
		return strings.HasPrefix(repo, prefix+"/")
	}
	return p == repo
}

// HashToken returns the hex SHA-256 auth.json stores for token.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewToken returns a random token for a user: 26 characters, 130 bits.
func NewToken() string {
	return rand.Text()
}

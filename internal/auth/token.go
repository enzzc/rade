package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Claims is what a bearer token grants.
type Claims struct {
	// Subject is the user name, empty for an anonymous client.
	Subject string  `json:"sub,omitempty"`
	Expires int64   `json:"exp"`
	Access  []Grant `json:"access,omitempty"`
}

// Grant is the set of actions a token allows on one repository.
type Grant struct {
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// Can reports whether the claims allow action on repo.
func (c Claims) Can(repo, action string) bool {
	for _, g := range c.Access {
		if g.Name == repo && slices.Contains(g.Actions, action) {
			return true
		}
	}
	return false
}

// Signer issues and checks bearer tokens. Clients treat tokens as opaque,
// so they are simply the claims as JSON and an HMAC-SHA256, both
// base64url-encoded.
type Signer struct {
	key []byte
	// Now defaults to time.Now.
	Now func() time.Time
}

// NewSigner returns a signer using key. Every instance serving the same
// registry must use the same key.
func NewSigner(key []byte) *Signer {
	return &Signer{key: key, Now: time.Now}
}

// ErrInvalidToken reports a token that is malformed, forged or expired.
var ErrInvalidToken = errors.New("invalid or expired token")

var b64 = base64.RawURLEncoding

func (s *Signer) mac(payload string) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

// Sign returns a token for c.
func (s *Signer) Sign(c Claims) (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	payload := b64.EncodeToString(data)
	return payload + "." + b64.EncodeToString(s.mac(payload)), nil
}

// Verify checks a token and returns its claims.
func (s *Signer) Verify(token string) (Claims, error) {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok {
		return Claims{}, ErrInvalidToken
	}
	got, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(payload)) {
		return Claims{}, ErrInvalidToken
	}
	data, err := b64.DecodeString(payload)
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	var c Claims
	if err := json.Unmarshal(data, &c); err != nil {
		return Claims{}, ErrInvalidToken
	}
	if s.Now().Unix() >= c.Expires {
		return Claims{}, ErrInvalidToken
	}
	return c, nil
}

// Scope is one scope parameter of a token request, such as
// "repository:team/app:pull,push".
type Scope struct {
	Type    string
	Name    string
	Actions []string
}

// ParseScope parses a scope. ok is false if it is malformed.
func ParseScope(s string) (Scope, bool) {
	typ, rest, ok := strings.Cut(s, ":")
	if !ok {
		return Scope{}, false
	}
	i := strings.LastIndex(rest, ":")
	if i < 0 {
		return Scope{}, false
	}
	return Scope{Type: typ, Name: rest[:i], Actions: strings.Split(rest[i+1:], ",")}, true
}

// Grant returns what cfg lets user (empty for anonymous) have of the
// requested scopes. Unknown scope types and actions are left out.
func (cfg *Config) Grant(user string, scopes []Scope) []Grant {
	var grants []Grant
	for _, sc := range scopes {
		if sc.Type != "repository" || !ValidName(sc.Name) {
			continue
		}
		allowed := cfg.Allowed(user, sc.Name)
		var actions []string
		for _, a := range sc.Actions {
			switch {
			case a == "*":
				actions = append(actions, allowed...)
			case slices.Contains(allowed, a):
				actions = append(actions, a)
			}
		}
		slices.Sort(actions)
		actions = slices.Compact(actions)
		if len(actions) == 0 {
			continue
		}
		// Merge repeated scopes for one repository.
		if i := slices.IndexFunc(grants, func(g Grant) bool { return g.Name == sc.Name }); i >= 0 {
			actions = slices.Compact(slices.Sorted(slices.Values(append(grants[i].Actions, actions...))))
			grants[i].Actions = actions
			continue
		}
		grants = append(grants, Grant{Name: sc.Name, Actions: actions})
	}
	return grants
}

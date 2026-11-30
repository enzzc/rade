package registry

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/enzzc/rade/internal/auth"
)

// The registry uses the token flow of the distribution spec: /v2/ answers
// 401 with a Bearer challenge naming /token; clients ask /token for a
// token covering the repositories and actions they need, with Basic
// credentials if logged in and none otherwise, then retry with it. This is
// what lets anonymous clients pull public repositories from a registry
// where pushing needs a login: docker sends no credentials on its own to a
// registry whose /v2/ answered 200, and fails outright on a Basic
// challenge when it has none.

const service = "rade"

// realm is the token endpoint's URL as clients must reach it.
func (h *Handler) realm(r *http.Request) string {
	if h.public != "" {
		return h.public + "/token"
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/token"
}

// authorize checks the request's bearer token for action on repo (or just
// for a valid token when repo is empty). If it falls short it answers 401
// with a challenge for the scope needed and returns false.
func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, repo, action string) (auth.Claims, bool) {
	var claims auth.Claims
	err := auth.ErrInvalidToken
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		claims, err = h.signer.Verify(tok)
	}
	if err == nil && (repo == "" || claims.Can(repo, action)) {
		return claims, true
	}

	challenge := fmt.Sprintf(`Bearer realm=%q,service=%q`, h.realm(r), service)
	if repo != "" {
		actions := action
		if action == auth.Push {
			actions = "pull,push"
		}
		challenge += fmt.Sprintf(`,scope="repository:%s:%s"`, repo, actions)
		if err == nil {
			challenge += `,error="insufficient_scope"`
		}
	}
	w.Header().Set("WWW-Authenticate", challenge)
	msg := "authentication required"
	if err == nil {
		msg = "access to the requested resource is denied"
	}
	writeError(w, http.StatusUnauthorized, codeUnauthorized, msg)
	return claims, false
}

type tokenResponse struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	IssuedAt    string `json:"issued_at"`
}

// serveToken issues bearer tokens, by GET with optional Basic credentials
// or by POST with an OAuth2 password grant, which docker tries first.
// Without credentials the token carries what anonymous clients may do;
// with wrong ones the request fails, which is how docker login learns the
// token is wrong.
func (h *Handler) serveToken(w http.ResponseWriter, r *http.Request) string {
	if !allow(w, r, http.MethodGet, http.MethodPost) {
		return ""
	}
	cfg := h.auth.Config(r.Context())
	var name, token, scopeParam string
	var hasCreds bool
	var scopeValues []string
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			writeTokenError(w, http.StatusBadRequest, "invalid_request")
			return ""
		}
		if r.PostForm.Get("grant_type") != "password" {
			// rade issues no refresh tokens, so clients never hold one.
			writeTokenError(w, http.StatusBadRequest, "unsupported_grant_type")
			return ""
		}
		name, token, hasCreds = r.PostForm.Get("username"), r.PostForm.Get("password"), true
		scopeParam = r.PostForm.Get("scope")
	} else {
		if r.Header.Get("Authorization") != "" {
			var ok bool
			name, token, ok = r.BasicAuth()
			hasCreds = true
			if !ok {
				name, token = "", ""
			}
		}
		scopeValues = r.URL.Query()["scope"]
	}
	user := ""
	if hasCreds {
		if !cfg.Authenticate(name, token) {
			w.Header().Set("WWW-Authenticate", `Basic realm="rade"`)
			writeError(w, http.StatusUnauthorized, codeUnauthorized, "invalid user name or token")
			return name
		}
		user = name
	}

	var scopes []auth.Scope
	for _, s := range append(scopeValues, scopeParam) {
		// OAuth2 requests, and some clients, join scopes with spaces.
		for f := range strings.FieldsSeq(s) {
			if sc, ok := auth.ParseScope(f); ok {
				scopes = append(scopes, sc)
			}
		}
	}
	now := h.signer.Now()
	tok, err := h.signer.Sign(auth.Claims{
		Subject: user,
		Expires: now.Add(h.tokenTTL).Unix(),
		Access:  cfg.Grant(user, scopes),
	})
	if err != nil {
		h.internalError(w, r, err)
		return user
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(tokenResponse{
		Token:       tok,
		AccessToken: tok,
		ExpiresIn:   int(h.tokenTTL / time.Second),
		IssuedAt:    now.UTC().Format(time.RFC3339),
	})
	return user
}

// writeTokenError answers a failed OAuth2 token request.
func writeTokenError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{code})
}

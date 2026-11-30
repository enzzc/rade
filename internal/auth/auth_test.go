package auth

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/enzzc/rade/internal/storage"
)

const sample = `{
  "anonymous": {"pull": ["public/*", "tools/caddy"]},
  "users": {
    "ci":     {"token_sha256": "%CI%", "push": ["*"]},
    "server": {"token_sha256": "%SERVER%", "pull": ["*"]},
    "team":   {"token_sha256": "%SERVER%", "pull": ["*"], "push": ["team/*"]}
  }
}`

func sampleConfig(t *testing.T) *Config {
	t.Helper()
	data := strings.NewReplacer("%CI%", HashToken("ci-token"), "%SERVER%", HashToken("server-token")).Replace(sample)
	c, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAuthenticate(t *testing.T) {
	c := sampleConfig(t)
	for _, tc := range []struct {
		user, token string
		want        bool
	}{
		{"ci", "ci-token", true},
		{"ci", "server-token", false},
		{"server", "server-token", true},
		{"nobody", "ci-token", false},
		{"ci", "", false},
		{"", "", false},
	} {
		if got := c.Authenticate(tc.user, tc.token); got != tc.want {
			t.Errorf("Authenticate(%q, %q) = %v, want %v", tc.user, tc.token, got, tc.want)
		}
	}
}

func TestAllowed(t *testing.T) {
	c := sampleConfig(t)
	all := []string{Pull, Push, Delete}
	for _, tc := range []struct {
		user, repo string
		want       []string
	}{
		{"", "public/app", []string{Pull}},
		{"", "public/deep/app", []string{Pull}},
		{"", "public", nil},
		{"", "publicity", nil},
		{"", "tools/caddy", []string{Pull}},
		{"", "tools/caddy2", nil},
		{"", "private/app", nil},
		{"ci", "anything/at/all", all},
		{"server", "private/app", []string{Pull}},
		{"team", "team/app", all},
		{"team", "other/app", []string{Pull}},
		{"nobody", "public/app", nil},
	} {
		if got := c.Allowed(tc.user, tc.repo); !slices.Equal(got, tc.want) {
			t.Errorf("Allowed(%q, %q) = %v, want %v", tc.user, tc.repo, got, tc.want)
		}
	}
}

func TestParseRejects(t *testing.T) {
	hash := HashToken("x")
	for name, data := range map[string]string{
		"anonymous push": `{"anonymous": {"push": ["*"]}}`,
		"bad hash":       `{"users": {"a": {"token_sha256": "abc"}}}`,
		"bad pattern":    `{"users": {"a": {"token_sha256": "` + hash + `", "pull": ["Upper/*"]}}}`,
		"bad user":       `{"users": {"a:b": {"token_sha256": "` + hash + `"}}}`,
		"unknown field":  `{"user": {}}`,
		"trailing data":  `{} {}`,
		"not json":       `nope`,
	} {
		if _, err := Parse([]byte(data)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	if _, err := Parse([]byte(`{}`)); err != nil {
		t.Errorf("empty config: %v", err)
	}
}

func TestGrant(t *testing.T) {
	c := sampleConfig(t)
	scopes := func(ss ...string) []Scope {
		var out []Scope
		for _, s := range ss {
			sc, ok := ParseScope(s)
			if !ok {
				t.Fatalf("ParseScope(%q) failed", s)
			}
			out = append(out, sc)
		}
		return out
	}
	got := c.Grant("", scopes("repository:public/app:pull,push", "repository:private/app:pull", "registry:catalog:*"))
	want := []Grant{{Name: "public/app", Actions: []string{Pull}}}
	if !slices.EqualFunc(got, want, grantEqual) {
		t.Errorf("anonymous grant = %+v, want %+v", got, want)
	}
	got = c.Grant("ci", scopes("repository:a/b:push", "repository:a/b:pull", "repository:c:*"))
	want = []Grant{
		{Name: "a/b", Actions: []string{Pull, Push}},
		{Name: "c", Actions: []string{Delete, Pull, Push}},
	}
	if !slices.EqualFunc(got, want, grantEqual) {
		t.Errorf("ci grant = %+v, want %+v", got, want)
	}
}

func grantEqual(a, b Grant) bool {
	return a.Name == b.Name && slices.Equal(a.Actions, b.Actions)
}

func TestParseScope(t *testing.T) {
	sc, ok := ParseScope("repository:team/app:pull,push")
	if !ok || sc.Type != "repository" || sc.Name != "team/app" || !slices.Equal(sc.Actions, []string{"pull", "push"}) {
		t.Errorf("ParseScope = %+v, %v", sc, ok)
	}
	for _, bad := range []string{"", "repository", "repository:x"} {
		if _, ok := ParseScope(bad); ok {
			t.Errorf("ParseScope(%q) succeeded", bad)
		}
	}
}

func TestSigner(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := NewSigner([]byte("key"))
	s.Now = func() time.Time { return now }
	c := Claims{Subject: "ci", Expires: now.Add(time.Minute).Unix(), Access: []Grant{{Name: "a", Actions: []string{Pull}}}}
	tok, err := s.Sign(c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Verify(tok)
	if err != nil || got.Subject != "ci" || !got.Can("a", Pull) || got.Can("a", Push) || got.Can("b", Pull) {
		t.Errorf("Verify = %+v, %v", got, err)
	}

	other := NewSigner([]byte("other key"))
	other.Now = s.Now
	if _, err := other.Verify(tok); err == nil {
		t.Error("token verified with another key")
	}
	payload, _, _ := strings.Cut(tok, ".")
	if _, err := s.Verify(payload + ".AAAA"); err == nil {
		t.Error("forged signature verified")
	}
	now = now.Add(2 * time.Minute)
	if _, err := s.Verify(tok); err == nil {
		t.Error("expired token verified")
	}
}

func TestLoader(t *testing.T) {
	m := storage.NewMemory()
	now := time.Unix(0, 0)
	l := &Loader{Store: m, TTL: time.Minute, Now: func() time.Time { return now }}
	ctx := context.Background()

	if c := l.Config(ctx); len(c.Users) != 0 || c.Allowed("", "x") != nil {
		t.Fatalf("config without auth.json = %+v", c)
	}
	write := func(s string) {
		if err := m.Put(ctx, Key, []byte(s), "application/json"); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"anonymous": {"pull": ["*"]}}`)
	if c := l.Config(ctx); c.Allowed("", "x") != nil {
		t.Error("auth.json re-read before the TTL")
	}
	now = now.Add(time.Minute)
	if c := l.Config(ctx); c.Allowed("", "x") == nil {
		t.Error("auth.json not re-read after the TTL")
	}
	write(`broken`)
	now = now.Add(time.Minute)
	if c := l.Config(ctx); c.Allowed("", "x") == nil {
		t.Error("broken auth.json replaced the last good one")
	}
}

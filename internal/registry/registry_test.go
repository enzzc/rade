package registry

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/enzzc/rade/internal/auth"
	"github.com/enzzc/rade/internal/storage"
)

const authJSON = `{
  "anonymous": {"pull": ["public/*"]},
  "users": {
    "ci":     {"token_sha256": "%s", "push": ["*"]},
    "reader": {"token_sha256": "%s", "pull": ["*"]},
    "team":   {"token_sha256": "%s", "push": ["team/*"]}
  }
}`

type env struct {
	t     *testing.T
	store *storage.Memory
	srv   *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	m := storage.NewMemory()
	cfg := fmt.Sprintf(authJSON, auth.HashToken("ci-token"), auth.HashToken("reader-token"), auth.HashToken("team-token"))
	if err := m.Put(t.Context(), auth.Key, []byte(cfg), ""); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	h := New(Config{
		Store:    m,
		Auth:     &auth.Loader{Store: m, TTL: time.Minute, Logger: logger},
		Signer:   auth.NewSigner([]byte("test key")),
		PartSize: storage.MinPartSize,
		Logger:   logger,
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &env{t: t, store: m, srv: srv}
}

// client talks to the registry the way docker does: on a 401 it fetches a
// token for the challenged scope from the realm and retries once.
type client struct {
	e           *env
	user, token string // empty for anonymous
	bearer      string
	extraScope  string // also requested, as docker does for mounts
}

func (e *env) client(user string) *client {
	c := &client{e: e, user: user}
	if user != "" {
		c.token = user + "-token"
	}
	return c
}

var challengeRE = regexp.MustCompile(`(\w+)="([^"]*)"`)

func (c *client) fetchToken(challenge string) {
	t := c.e.t
	t.Helper()
	params := map[string]string{}
	for _, m := range challengeRE.FindAllStringSubmatch(challenge, -1) {
		params[m[1]] = m[2]
	}
	q := url.Values{"service": {params["service"]}}
	if s := params["scope"]; s != "" {
		q.Add("scope", s)
	}
	if c.extraScope != "" {
		q.Add("scope", c.extraScope)
	}
	req, _ := http.NewRequest(http.MethodGet, params["realm"]+"?"+q.Encode(), nil)
	if c.user != "" {
		req.SetBasicAuth(c.user, c.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		c.bearer = ""
		return
	}
	var tr tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		t.Fatal(err)
	}
	c.bearer = tr.Token
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (r response) code() string {
	var e struct{ Errors []apiError }
	_ = json.Unmarshal(r.body, &e)
	if len(e.Errors) == 0 {
		return ""
	}
	return e.Errors[0].Code
}

func (c *client) do(method, path string, body []byte, header ...string) response {
	t := c.e.t
	t.Helper()
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequest(method, c.e.srv.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		if c.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+c.bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.fetchToken(resp.Header.Get("WWW-Authenticate"))
			continue
		}
		return response{resp.StatusCode, resp.Header, data}
	}
}

// withDigest adds the digest to an upload URL the way clients do, keeping
// the query rade put in it.
func withDigest(loc, d string) string {
	u, err := url.Parse(loc)
	if err != nil {
		panic(err)
	}
	q := u.Query()
	q.Set("digest", d)
	u.RawQuery = q.Encode()
	return u.String()
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func randomBlob(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func expect(t *testing.T, what string, r response, status int) {
	t.Helper()
	if r.status != status {
		t.Fatalf("%s: status %d, want %d: %s", what, r.status, status, r.body)
	}
}

// pushBlob uploads b the way docker does: POST, one PATCH, PUT.
func (c *client) pushBlob(repo string, b []byte) string {
	t := c.e.t
	t.Helper()
	d := digestOf(b)
	r := c.do("POST", "/v2/"+repo+"/blobs/uploads/", nil)
	expect(t, "start upload", r, http.StatusAccepted)
	loc := r.header.Get("Location")
	r = c.do("PATCH", loc, b, "Content-Type", "application/octet-stream")
	expect(t, "patch", r, http.StatusAccepted)
	if want := fmt.Sprintf("0-%d", max(len(b)-1, 0)); r.header.Get("Range") != want {
		t.Errorf("Range after patch = %q, want %q", r.header.Get("Range"), want)
	}
	r = c.do("PUT", withDigest(r.header.Get("Location"), d), nil)
	expect(t, "finish upload", r, http.StatusCreated)
	if r.header.Get("Docker-Content-Digest") != d {
		t.Errorf("Docker-Content-Digest = %q, want %q", r.header.Get("Docker-Content-Digest"), d)
	}
	return d
}

type image struct {
	config, layer []byte
	manifest      []byte
	digest        string
}

func newImage(layerSize int) image {
	img := image{config: []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers"}}`), layer: randomBlob(layerSize)}
	img.manifest = fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		ociManifest, digestOf(img.config), len(img.config), digestOf(img.layer), len(img.layer))
	img.digest = digestOf(img.manifest)
	return img
}

func (c *client) pushImage(repo, tag string, img image) {
	t := c.e.t
	t.Helper()
	c.pushBlob(repo, img.config)
	c.pushBlob(repo, img.layer)
	r := c.do("PUT", "/v2/"+repo+"/manifests/"+tag, img.manifest, "Content-Type", ociManifest)
	expect(t, "put manifest", r, http.StatusCreated)
	if r.header.Get("Docker-Content-Digest") != img.digest {
		t.Errorf("manifest digest = %q, want %q", r.header.Get("Docker-Content-Digest"), img.digest)
	}
}

func (c *client) checkPull(repo, tag string, img image) {
	t := c.e.t
	t.Helper()
	r := c.do("GET", "/v2/"+repo+"/manifests/"+tag, nil, "Accept", ociManifest)
	expect(t, "get manifest", r, http.StatusOK)
	if !bytes.Equal(r.body, img.manifest) || r.header.Get("Content-Type") != ociManifest || r.header.Get("Docker-Content-Digest") != img.digest {
		t.Fatalf("manifest: type %q digest %q body %s", r.header.Get("Content-Type"), r.header.Get("Docker-Content-Digest"), r.body)
	}
	for _, b := range [][]byte{img.config, img.layer} {
		r := c.do("GET", "/v2/"+repo+"/blobs/"+digestOf(b), nil)
		expect(t, "get blob", r, http.StatusOK)
		if !bytes.Equal(r.body, b) {
			t.Fatalf("blob %s: got %d bytes, want %d", digestOf(b), len(r.body), len(b))
		}
	}
}

// leftovers lists what uploads left in the bucket.
func (e *env) leftovers() []string {
	var keys []string
	for info, err := range e.store.List(e.t.Context(), "uploads/", "") {
		if err != nil {
			e.t.Fatal(err)
		}
		keys = append(keys, info.Key)
	}
	if n := e.store.Uploads(); n > 0 {
		keys = append(keys, fmt.Sprintf("%d open multipart uploads", n))
	}
	return keys
}

func TestPushPull(t *testing.T) {
	e := newEnv(t)
	// Over two parts, so the layer goes through a multipart upload.
	img := newImage(2*storage.MinPartSize + 12345)
	e.client("ci").pushImage("team/app", "v1", img)
	reader := e.client("reader")
	reader.checkPull("team/app", "v1", img)
	reader.checkPull("team/app", img.digest, img)

	r := reader.do("HEAD", "/v2/team/app/manifests/v1", nil)
	expect(t, "head manifest", r, http.StatusOK)
	if r.header.Get("Content-Length") != fmt.Sprint(len(img.manifest)) || r.header.Get("Docker-Content-Digest") != img.digest {
		t.Errorf("HEAD manifest headers: %v", r.header)
	}
	r = reader.do("HEAD", "/v2/team/app/blobs/"+digestOf(img.layer), nil)
	expect(t, "head blob", r, http.StatusOK)
	if r.header.Get("Content-Length") != fmt.Sprint(len(img.layer)) {
		t.Errorf("HEAD blob Content-Length = %s", r.header.Get("Content-Length"))
	}
	r = reader.do("GET", "/v2/team/app/tags/list", nil)
	expect(t, "tags", r, http.StatusOK)
	if !strings.Contains(string(r.body), `"tags":["v1"]`) {
		t.Errorf("tags = %s", r.body)
	}
	if l := e.leftovers(); len(l) > 0 {
		t.Errorf("leftovers: %q", l)
	}
}

func TestChunkedUpload(t *testing.T) {
	e := newEnv(t)
	c := e.client("ci")
	blob := randomBlob(3*storage.MinPartSize + 777)
	r := c.do("POST", "/v2/app/blobs/uploads/", nil)
	expect(t, "start", r, http.StatusAccepted)
	loc := r.header.Get("Location")

	// Chunks smaller and larger than a part, ending mid-part, each sent
	// as its own request.
	sizes := []int{1 << 20, 3 << 20, 1, storage.MinPartSize + 5, 4 << 20}
	off := 0
	var first string
	for _, n := range sizes {
		chunk := blob[off : off+n]
		r = c.do("PATCH", loc, chunk, "Content-Range", fmt.Sprintf("%d-%d", off, off+n-1))
		expect(t, "patch", r, http.StatusAccepted)
		off += n
		if first == "" {
			first = loc
		}
		loc = r.header.Get("Location")
	}
	// Each chunk moved the upload on: an earlier Location is stale.
	expect(t, "stale location", c.do("GET", first, nil), http.StatusNotFound)

	// A chunk that does not continue the upload is refused.
	r = c.do("PATCH", loc, []byte("x"), "Content-Range", "0-0")
	expect(t, "out-of-order patch", r, http.StatusRequestedRangeNotSatisfiable)

	r = c.do("GET", loc, nil)
	expect(t, "status", r, http.StatusNoContent)
	if want := fmt.Sprintf("0-%d", off-1); r.header.Get("Range") != want {
		t.Errorf("status Range = %q, want %q", r.header.Get("Range"), want)
	}

	// The last chunk comes with the PUT.
	r = c.do("PUT", withDigest(loc, digestOf(blob)), blob[off:])
	expect(t, "finish", r, http.StatusCreated)
	r = c.do("GET", "/v2/app/blobs/"+digestOf(blob), nil)
	expect(t, "get", r, http.StatusOK)
	if !bytes.Equal(r.body, blob) {
		t.Fatalf("blob differs: %d bytes, want %d", len(r.body), len(blob))
	}
	if l := e.leftovers(); len(l) > 0 {
		t.Errorf("leftovers: %q", l)
	}
}

func TestMonolithicUpload(t *testing.T) {
	e := newEnv(t)
	c := e.client("ci")
	for _, size := range []int{0, 100, storage.MinPartSize + 1} {
		blob := randomBlob(size)
		r := c.do("POST", "/v2/app/blobs/uploads/?digest="+digestOf(blob), blob)
		expect(t, "monolithic upload", r, http.StatusCreated)
		r = c.do("GET", "/v2/app/blobs/"+digestOf(blob), nil)
		expect(t, "get", r, http.StatusOK)
		if !bytes.Equal(r.body, blob) {
			t.Errorf("size %d: blob differs", size)
		}
	}
	if l := e.leftovers(); len(l) > 0 {
		t.Errorf("leftovers: %q", l)
	}
}

func TestDigestMismatch(t *testing.T) {
	e := newEnv(t)
	c := e.client("ci")
	for _, size := range []int{10, 2*storage.MinPartSize + 1} {
		r := c.do("POST", "/v2/app/blobs/uploads/", nil)
		loc := r.header.Get("Location")
		r = c.do("PATCH", loc, randomBlob(size))
		expect(t, "patch", r, http.StatusAccepted)
		wrong := digestOf([]byte("something else"))
		r = c.do("PUT", withDigest(r.header.Get("Location"), wrong), nil)
		expect(t, "finish with wrong digest", r, http.StatusBadRequest)
		if r.code() != codeDigestInvalid {
			t.Errorf("code = %s", r.code())
		}
		r = c.do("HEAD", "/v2/app/blobs/"+wrong, nil)
		expect(t, "head wrong digest", r, http.StatusNotFound)
	}
	if l := e.leftovers(); len(l) > 0 {
		t.Errorf("leftovers: %q", l)
	}
}

func TestCancelUpload(t *testing.T) {
	e := newEnv(t)
	c := e.client("ci")
	r := c.do("POST", "/v2/app/blobs/uploads/", nil)
	loc := r.header.Get("Location")
	r = c.do("PATCH", loc, randomBlob(storage.MinPartSize+10))
	expect(t, "patch", r, http.StatusAccepted)
	loc = r.header.Get("Location")
	expect(t, "cancel", c.do("DELETE", loc, nil), http.StatusNoContent)
	expect(t, "status after cancel", c.do("GET", loc, nil), http.StatusNotFound)
	if l := e.leftovers(); len(l) > 0 {
		t.Errorf("leftovers: %q", l)
	}
	// Another repository's path does not reach an upload.
	r = c.do("POST", "/v2/app/blobs/uploads/", nil)
	other := strings.Replace(r.header.Get("Location"), "/v2/app/", "/v2/other/", 1)
	expect(t, "upload through another repo", c.do("GET", other, nil), http.StatusNotFound)
}

func TestAccess(t *testing.T) {
	e := newEnv(t)
	img := newImage(1000)
	ci := e.client("ci")
	ci.pushImage("public/app", "v1", img)
	ci.pushImage("private/app", "v1", img)

	anon := e.client("")
	r := anon.do("GET", "/v2/", nil)
	expect(t, "anonymous ping", r, http.StatusOK)
	anon.checkPull("public/app", "v1", img)
	r = anon.do("GET", "/v2/private/app/manifests/v1", nil)
	expect(t, "anonymous private pull", r, http.StatusUnauthorized)
	if r.code() != codeUnauthorized || !strings.Contains(r.header.Get("WWW-Authenticate"), `scope="repository:private/app:pull"`) {
		t.Errorf("private pull answer: %v %s", r.header, r.body)
	}
	expect(t, "anonymous push", anon.do("POST", "/v2/public/app/blobs/uploads/", nil), http.StatusUnauthorized)
	expect(t, "anonymous manifest push", anon.do("PUT", "/v2/public/app/manifests/v2", img.manifest, "Content-Type", ociManifest), http.StatusUnauthorized)

	reader := e.client("reader")
	reader.checkPull("private/app", "v1", img)
	expect(t, "reader push", reader.do("POST", "/v2/private/app/blobs/uploads/", nil), http.StatusUnauthorized)
	expect(t, "reader delete", reader.do("DELETE", "/v2/private/app/manifests/v1", nil), http.StatusUnauthorized)

	team := e.client("team")
	expect(t, "team push outside team/", team.do("POST", "/v2/private/app/blobs/uploads/", nil), http.StatusUnauthorized)
	expect(t, "team push", team.do("POST", "/v2/team/app/blobs/uploads/", nil), http.StatusAccepted)

	// No token at all, or a bad one.
	resp, err := http.Get(e.srv.URL + "/v2/public/app/manifests/v1")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), `Bearer realm="`+e.srv.URL+`/token"`) {
		t.Errorf("no token: %s %v", resp.Status, resp.Header)
	}
	bad := e.client("ci")
	bad.token = "wrong"
	expect(t, "wrong token", bad.do("GET", "/v2/", nil), http.StatusUnauthorized)
	if bad.bearer != "" {
		t.Error("token issued for a wrong password")
	}
}

func TestBlobsAreLinkedPerRepository(t *testing.T) {
	e := newEnv(t)
	img := newImage(1000)
	e.client("ci").pushImage("private/app", "v1", img)
	e.client("ci").pushImage("public/app", "v1", newImage(500))
	// The private layer's digest is no key to it through a public repo.
	r := e.client("").do("GET", "/v2/public/app/blobs/"+digestOf(img.layer), nil)
	expect(t, "private blob through public repo", r, http.StatusNotFound)
	r = e.client("").do("GET", "/v2/public/app/manifests/"+img.digest, nil)
	expect(t, "private manifest through public repo", r, http.StatusNotFound)
}

func TestMount(t *testing.T) {
	e := newEnv(t)
	ci := e.client("ci")
	d := ci.pushBlob("private/base", []byte("shared layer"))

	ci.extraScope = "repository:private/base:pull"
	r := ci.do("POST", "/v2/other/app/blobs/uploads/?mount="+d+"&from=private/base", nil)
	expect(t, "mount", r, http.StatusCreated)
	expect(t, "mounted blob", ci.do("HEAD", "/v2/other/app/blobs/"+d, nil), http.StatusOK)

	// team may push team/* but not pull private/base: no mount, a plain
	// upload instead.
	team := e.client("team")
	team.extraScope = "repository:private/base:pull"
	r = team.do("POST", "/v2/team/app/blobs/uploads/?mount="+d+"&from=private/base", nil)
	expect(t, "mount without pull access", r, http.StatusAccepted)
	expect(t, "unmounted blob", team.do("HEAD", "/v2/team/app/blobs/"+d, nil), http.StatusNotFound)
}

func TestDeduplicates(t *testing.T) {
	e := newEnv(t)
	img := newImage(storage.MinPartSize + 100)
	e.client("ci").pushImage("a", "v1", img)
	e.client("ci").pushImage("b", "v1", img)
	n := 0
	for _, err := range e.store.List(t.Context(), "blobs/", "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 3 {
		t.Errorf("%d blobs stored, want 3 (config, layer, manifest)", n)
	}
	e.client("reader").checkPull("b", "v1", img)
	if l := e.leftovers(); len(l) > 0 {
		t.Errorf("leftovers: %q", l)
	}
}

func TestManifestValidation(t *testing.T) {
	e := newEnv(t)
	ci := e.client("ci")
	img := newImage(100)
	ci.pushBlob("app", img.config)

	r := ci.do("PUT", "/v2/app/manifests/v1", img.manifest, "Content-Type", ociManifest)
	expect(t, "manifest with a missing layer", r, http.StatusBadRequest)
	if r.code() != codeManifestBlobUnknown {
		t.Errorf("code = %s", r.code())
	}
	ci.pushBlob("app", img.layer)
	r = ci.do("PUT", "/v2/app/manifests/"+digestOf([]byte("other")), img.manifest, "Content-Type", ociManifest)
	expect(t, "manifest under the wrong digest", r, http.StatusBadRequest)
	r = ci.do("PUT", "/v2/app/manifests/v1", img.manifest, "Content-Type", ociIndex)
	expect(t, "manifest with a mismatched type", r, http.StatusBadRequest)
	r = ci.do("PUT", "/v2/app/manifests/v1", []byte(`{"schemaVersion":1}`), "Content-Type", "application/vnd.docker.distribution.manifest.v1+json")
	expect(t, "schema 1", r, http.StatusBadRequest)
	r = ci.do("PUT", "/v2/app/manifests/v1", img.manifest, "Content-Type", ociManifest)
	expect(t, "valid manifest", r, http.StatusCreated)

	// An index needs its children pushed first.
	child := img.digest
	missing := digestOf([]byte("no such manifest"))
	index := func(d string) []byte {
		return fmt.Appendf(nil, `{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":1,"platform":{"architecture":"amd64","os":"linux"}}]}`, ociIndex, ociManifest, d)
	}
	r = ci.do("PUT", "/v2/app/manifests/multi", index(missing), "Content-Type", ociIndex)
	expect(t, "index with a missing child", r, http.StatusBadRequest)
	r = ci.do("PUT", "/v2/app/manifests/multi", index(child), "Content-Type", ociIndex)
	expect(t, "index", r, http.StatusCreated)
	r = e.client("reader").do("GET", "/v2/app/manifests/multi", nil)
	expect(t, "get index", r, http.StatusOK)
	if r.header.Get("Content-Type") != ociIndex {
		t.Errorf("index Content-Type = %q", r.header.Get("Content-Type"))
	}
}

func TestTags(t *testing.T) {
	e := newEnv(t)
	ci := e.client("ci")
	img := newImage(10)
	ci.pushImage("app", "a", img)
	for _, tag := range []string{"b", "c", "d"} {
		expect(t, "tag", ci.do("PUT", "/v2/app/manifests/"+tag, img.manifest, "Content-Type", ociManifest), http.StatusCreated)
	}
	r := ci.do("GET", "/v2/app/tags/list?n=2", nil)
	expect(t, "tags page", r, http.StatusOK)
	if !strings.Contains(string(r.body), `"tags":["a","b"]`) || r.header.Get("Link") != `</v2/app/tags/list?last=b&n=2>; rel="next"` {
		t.Errorf("page 1: %s Link %q", r.body, r.header.Get("Link"))
	}
	r = ci.do("GET", "/v2/app/tags/list?n=2&last=b", nil)
	if !strings.Contains(string(r.body), `"tags":["c","d"]`) || r.header.Get("Link") != "" {
		t.Errorf("page 2: %s Link %q", r.body, r.header.Get("Link"))
	}
	expect(t, "unknown repo tags", ci.do("GET", "/v2/nothing/tags/list", nil), http.StatusNotFound)

	// Deleting a tag keeps the manifest; deleting the manifest drops its
	// remaining tags.
	expect(t, "delete tag", ci.do("DELETE", "/v2/app/manifests/a", nil), http.StatusAccepted)
	expect(t, "deleted tag", ci.do("GET", "/v2/app/manifests/a", nil), http.StatusNotFound)
	expect(t, "manifest by digest", ci.do("GET", "/v2/app/manifests/"+img.digest, nil), http.StatusOK)
	expect(t, "delete manifest", ci.do("DELETE", "/v2/app/manifests/"+img.digest, nil), http.StatusAccepted)
	expect(t, "tag of deleted manifest", ci.do("GET", "/v2/app/manifests/b", nil), http.StatusNotFound)
	r = ci.do("GET", "/v2/app/tags/list", nil)
	expect(t, "repo without manifests", r, http.StatusNotFound)
}

func TestParseRoute(t *testing.T) {
	for _, tc := range []struct {
		path string
		want route
		ok   bool
	}{
		{"/v2/", route{kind: "base"}, true},
		{"/v2", route{}, true},
		{"/v2/a/b/manifests/latest", route{"manifest", "a/b", "latest"}, true},
		{"/v2/a/blobs/sha256:00", route{"blob", "a", "sha256:00"}, true},
		{"/v2/a/b/c/blobs/uploads/", route{"upload", "a/b/c", ""}, true},
		{"/v2/a/blobs/uploads", route{"upload", "a", ""}, true},
		{"/v2/a/blobs/uploads/ID", route{"upload", "a", "ID"}, true},
		{"/v2/a/tags/list", route{"tags", "a", ""}, true},
		{"/v2/manifests/x", route{}, false},
		{"/v2/a/nothing", route{}, false},
		{"/other", route{}, false},
	} {
		got, ok := parseRoute(tc.path)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("parseRoute(%q) = %+v, %v; want %+v, %v", tc.path, got, ok, tc.want, tc.ok)
		}
	}
}

func TestRealm(t *testing.T) {
	h := New(Config{PublicURL: "https://reg.example.com/"})
	r := httptest.NewRequest("GET", "/v2/", nil)
	if got := h.realm(r); got != "https://reg.example.com/token" {
		t.Errorf("realm with PublicURL = %q", got)
	}
	h = New(Config{})
	r.Host = "reg.local:5000"
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := h.realm(r); got != "https://reg.local:5000/token" {
		t.Errorf("realm behind a proxy = %q", got)
	}
}

func TestTokenScopes(t *testing.T) {
	e := newEnv(t)
	req, _ := http.NewRequest("GET", e.srv.URL+"/token?service=rade&scope=repository:a:pull,push&scope=repository:b:pull", nil)
	req.SetBasicAuth("reader", "reader-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var tr tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		t.Fatal(err)
	}
	claims, err := auth.NewSigner([]byte("test key")).Verify(tr.Token)
	if err != nil {
		t.Fatal(err)
	}
	want := []auth.Grant{{Name: "a", Actions: []string{"pull"}}, {Name: "b", Actions: []string{"pull"}}}
	if claims.Subject != "reader" || !slices.EqualFunc(claims.Access, want, func(a, b auth.Grant) bool {
		return a.Name == b.Name && slices.Equal(a.Actions, b.Actions)
	}) || tr.ExpiresIn != 900 {
		t.Errorf("token = %+v, expires in %d", claims, tr.ExpiresIn)
	}
}

func TestTokenPasswordGrant(t *testing.T) {
	e := newEnv(t)
	post := func(form url.Values) (int, tokenResponse) {
		resp, err := http.PostForm(e.srv.URL+"/token", form)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var tr tokenResponse
		_ = json.NewDecoder(resp.Body).Decode(&tr)
		return resp.StatusCode, tr
	}
	status, tr := post(url.Values{"grant_type": {"password"}, "username": {"ci"}, "password": {"ci-token"},
		"service": {"rade"}, "scope": {"repository:a:pull,push repository:b:pull"}, "client_id": {"docker"}})
	if status != http.StatusOK {
		t.Fatalf("password grant: %d", status)
	}
	claims, err := auth.NewSigner([]byte("test key")).Verify(tr.Token)
	if err != nil || claims.Subject != "ci" || !claims.Can("a", "push") || !claims.Can("b", "pull") {
		t.Errorf("claims = %+v, %v", claims, err)
	}
	if status, _ := post(url.Values{"grant_type": {"password"}, "username": {"ci"}, "password": {"wrong"}}); status != http.StatusUnauthorized {
		t.Errorf("wrong password: %d", status)
	}
	if status, _ := post(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"x"}}); status != http.StatusBadRequest {
		t.Errorf("refresh grant: %d", status)
	}
}

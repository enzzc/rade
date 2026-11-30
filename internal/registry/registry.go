// Package registry serves the OCI Distribution API (what docker and
// podman push to and pull from) over a storage.Storage.
//
// Bucket layout:
//
//	blobs/sha256/<hex>                      layers, configs and manifests, stored once
//	repos/<name>/_blobs/sha256/<hex>        empty: this repository may serve this blob
//	repos/<name>/_manifests/sha256/<hex>    empty: this repository has this manifest
//	repos/<name>/_tags/<tag>                the tag's digest
//	uploads/<id>/state.json, tail, data     uploads in progress
//
// Blobs are shared between repositories, but each repository only serves
// those linked to it, so knowing a private layer's digest is not enough
// to fetch it through a public repository. Path components of repository
// names cannot start with "_", so the _blobs, _manifests and _tags
// directories never clash with a repository's.
package registry

import (
	"cmp"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/enzzc/rade/internal/auth"
	"github.com/enzzc/rade/internal/storage"
)

// Config configures a Handler.
type Config struct {
	Store  storage.Storage
	Auth   *auth.Loader
	Signer *auth.Signer
	// PublicURL is the registry's external base URL, such as
	// https://registry.example.com, used in the token realm. If empty it
	// is derived from each request's Host and X-Forwarded-Proto.
	PublicURL string
	// Redirect sends blob downloads to presigned URLs when the store
	// supports them, so layers do not flow through rade.
	Redirect bool
	// PartSize is the multipart part size for uploads. It defaults to
	// 16 MiB and cannot be below storage.MinPartSize.
	PartSize int
	// TokenTTL is how long bearer tokens last. It defaults to 15 minutes.
	TokenTTL time.Duration
	Logger   *slog.Logger
}

// Handler is the registry's HTTP handler.
type Handler struct {
	store    storage.Storage
	auth     *auth.Loader
	signer   *auth.Signer
	public   string
	redirect bool
	partSize int
	tokenTTL time.Duration
	log      *slog.Logger
}

// New returns a Handler for cfg.
func New(cfg Config) *Handler {
	return &Handler{
		store:    cfg.Store,
		auth:     cfg.Auth,
		signer:   cfg.Signer,
		public:   strings.TrimSuffix(cfg.PublicURL, "/"),
		redirect: cfg.Redirect,
		partSize: max(cmp.Or(cfg.PartSize, 16<<20), storage.MinPartSize),
		tokenTTL: cmp.Or(cfg.TokenTTL, 15*time.Minute),
		log:      cmp.Or(cfg.Logger, slog.Default()),
	}
}

// route is a parsed /v2/ request path.
type route struct {
	kind string // "base", "manifest", "blob", "upload", "tags"
	name string
	ref  string // tag or digest, upload ID
}

// parseRoute splits a /v2/ path. Repository names contain slashes, so it
// works from the end: the last components say what is asked for.
func parseRoute(path string) (route, bool) {
	rest, ok := strings.CutPrefix(path, "/v2/")
	if !ok {
		return route{}, path == "/v2"
	}
	if rest == "" {
		return route{kind: "base"}, true
	}
	segs := strings.Split(rest, "/")
	n := len(segs)
	at := func(i int) string { // i counts from the end, 1 being the last
		if i > n {
			return ""
		}
		return segs[n-i]
	}
	name := func(drop int) string { return strings.Join(segs[:max(n-drop, 0)], "/") }
	var r route
	switch {
	case at(2) == "tags" && at(1) == "list":
		r = route{kind: "tags", name: name(2)}
	case at(2) == "manifests":
		r = route{kind: "manifest", name: name(2), ref: at(1)}
	case at(2) == "blobs" && at(1) == "uploads":
		r = route{kind: "upload", name: name(2)}
	case at(3) == "blobs" && at(2) == "uploads":
		r = route{kind: "upload", name: name(3), ref: at(1)}
	case at(2) == "blobs":
		r = route{kind: "blob", name: name(2), ref: at(1)}
	default:
		return route{}, false
	}
	return r, r.name != ""
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	lw := &logWriter{ResponseWriter: w, status: http.StatusOK}
	user := h.serve(lw, r)
	h.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", lw.status,
		"bytes", lw.bytes, "user", user, "duration", time.Since(start).Round(time.Millisecond))
}

// serve handles a request and returns the user it acted for, for the log.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request) string {
	switch r.URL.Path {
	case "/healthz":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
		return ""
	case "/token":
		return h.serveToken(w, r)
	}

	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	rt, ok := parseRoute(r.URL.Path)
	if !ok {
		writeError(w, http.StatusNotFound, codeNotFound, "no such endpoint")
		return ""
	}
	if rt.kind == "base" {
		claims, ok := h.authorize(w, r, "", "")
		if ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		}
		return claims.Subject
	}
	if !auth.ValidName(rt.name) {
		writeError(w, http.StatusBadRequest, codeNameInvalid, "invalid repository name")
		return ""
	}

	action := auth.Pull
	switch {
	case rt.kind == "upload" || (rt.kind == "manifest" && r.Method == http.MethodPut):
		action = auth.Push
	case r.Method == http.MethodDelete:
		action = auth.Delete
	}
	claims, ok := h.authorize(w, r, rt.name, action)
	if !ok {
		return claims.Subject
	}

	switch rt.kind {
	case "manifest":
		h.serveManifest(w, r, rt)
	case "blob":
		h.serveBlob(w, r, rt)
	case "upload":
		h.serveUpload(w, r, rt, claims)
	case "tags":
		h.serveTags(w, r, rt)
	}
	return claims.Subject
}

// allow checks the request's method against the ones an endpoint takes.
func allow(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	if slices.Contains(methods, r.Method) {
		return true
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeError(w, http.StatusMethodNotAllowed, codeUnsupported, "method not allowed")
	return false
}

type logWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
	wrote  bool
}

func (w *logWriter) WriteHeader(status int) {
	if !w.wrote {
		w.status, w.wrote = status, true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *logWriter) Write(b []byte) (int, error) {
	w.wrote = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *logWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

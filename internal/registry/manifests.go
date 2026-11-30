package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/enzzc/rade/internal/storage"
)

// Manifest media types rade accepts. Docker schema 1 is long obsolete.
const (
	ociManifest    = "application/vnd.oci.image.manifest.v1+json"
	ociIndex       = "application/vnd.oci.image.index.v1+json"
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	dockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
)

// maxManifestSize is the largest manifest rade takes, the limit the spec
// suggests.
const maxManifestSize = 4 << 20

type descriptor struct {
	MediaType string   `json:"mediaType"`
	Digest    string   `json:"digest"`
	URLs      []string `json:"urls,omitempty"`
}

type manifestDoc struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        *descriptor  `json:"config"`
	Layers        []descriptor `json:"layers"`
	Manifests     []descriptor `json:"manifests"`
}

func (h *Handler) serveManifest(w http.ResponseWriter, r *http.Request, rt route) {
	if !allow(w, r, http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete) {
		return
	}
	switch r.Method {
	case http.MethodPut:
		h.putManifest(w, r, rt)
	case http.MethodDelete:
		h.deleteManifest(w, r, rt)
	default:
		h.getManifest(w, r, rt)
	}
}

var errUnknownManifest = errors.New("manifest unknown")

// resolve turns a tag or digest into the digest of a manifest in repo.
func (h *Handler) resolve(ctx context.Context, repo, ref string) (digest, error) {
	if d, ok := parseDigest(ref); ok {
		linked, err := exists(ctx, h.store, manifestLinkKey(repo, d))
		if err == nil && !linked {
			err = errUnknownManifest
		}
		return d, err
	}
	if !validTag(ref) {
		return "", errUnknownManifest
	}
	data, _, err := storage.ReadAll(ctx, h.store, tagKey(repo, ref))
	if errors.Is(err, storage.ErrNotFound) {
		return "", errUnknownManifest
	}
	if err != nil {
		return "", err
	}
	d, ok := parseDigest(strings.TrimSpace(string(data)))
	if !ok {
		return "", errors.New("tag " + repo + ":" + ref + " holds no valid digest")
	}
	return d, nil
}

func (h *Handler) getManifest(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	d, err := h.resolve(ctx, rt.name, rt.ref)
	if errors.Is(err, errUnknownManifest) {
		writeError(w, http.StatusNotFound, codeManifestUnknown, "manifest unknown")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	var data []byte
	var info storage.Info
	if r.Method == http.MethodHead {
		info, err = h.store.Head(ctx, blobKey(d))
	} else {
		data, info, err = storage.ReadAll(ctx, h.store, blobKey(d))
	}
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, codeManifestUnknown, "manifest missing from storage")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", info.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.Header().Set("Docker-Content-Digest", string(d))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// checkManifest parses a pushed manifest and returns its media type and
// the blobs and manifests it refers to.
func checkManifest(contentType string, body []byte) (mediaType string, blobs, children []digest, msg string) {
	if mt, _, err := mime.ParseMediaType(contentType); err == nil {
		contentType = mt
	}
	var doc manifestDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", nil, nil, "manifest is not valid JSON"
	}
	if doc.SchemaVersion != 2 {
		return "", nil, nil, "only schema version 2 manifests are supported"
	}
	switch contentType {
	case ociManifest, ociIndex, dockerManifest, dockerList:
		mediaType = contentType
		if doc.MediaType != "" && doc.MediaType != mediaType {
			return "", nil, nil, "Content-Type does not match the manifest's mediaType"
		}
	default:
		// Clients that send no type, or a generic one, are judged by the
		// document itself.
		mediaType = doc.MediaType
		if mediaType == "" {
			mediaType = ociManifest
			if doc.Manifests != nil {
				mediaType = ociIndex
			}
		}
	}
	parse := func(desc descriptor) (digest, bool) {
		d, ok := parseDigest(desc.Digest)
		if !ok {
			msg = "invalid digest " + strconv.Quote(desc.Digest)
		}
		return d, ok
	}
	switch mediaType {
	case ociManifest, dockerManifest:
		if doc.Config == nil {
			return "", nil, nil, "image manifest without config"
		}
		d, ok := parse(*doc.Config)
		if !ok {
			return "", nil, nil, msg
		}
		blobs = append(blobs, d)
		for _, l := range doc.Layers {
			d, ok := parse(l)
			if !ok {
				return "", nil, nil, msg
			}
			// Foreign layers (Windows base images) are fetched from
			// their URLs, never pushed.
			if len(l.URLs) == 0 {
				blobs = append(blobs, d)
			}
		}
	case ociIndex, dockerList:
		for _, m := range doc.Manifests {
			d, ok := parse(m)
			if !ok {
				return "", nil, nil, msg
			}
			children = append(children, d)
		}
	default:
		return "", nil, nil, "unsupported manifest type " + strconv.Quote(mediaType)
	}
	return mediaType, blobs, children, ""
}

func (h *Handler) putManifest(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxManifestSize+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, codeManifestInvalid, "reading manifest: "+err.Error())
		return
	}
	if len(body) > maxManifestSize {
		writeError(w, http.StatusRequestEntityTooLarge, codeSizeInvalid, "manifest larger than 4 MiB")
		return
	}
	sum := sha256.Sum256(body)
	d := digest("sha256:" + hex.EncodeToString(sum[:]))
	tag := ""
	if ref, ok := parseDigest(rt.ref); ok {
		if ref != d {
			writeError(w, http.StatusBadRequest, codeDigestInvalid, "manifest does not match digest "+string(ref))
			return
		}
	} else if validTag(rt.ref) {
		tag = rt.ref
	} else {
		writeError(w, http.StatusBadRequest, codeManifestInvalid, "invalid tag")
		return
	}

	mediaType, blobs, children, msg := checkManifest(r.Header.Get("Content-Type"), body)
	if msg != "" {
		writeError(w, http.StatusBadRequest, codeManifestInvalid, msg)
		return
	}
	for _, b := range blobs {
		ok, err := exists(ctx, h.store, blobLinkKey(rt.name, b))
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if !ok {
			writeError(w, http.StatusBadRequest, codeManifestBlobUnknown, "blob "+string(b)+" not pushed to this repository")
			return
		}
	}
	for _, c := range children {
		ok, err := exists(ctx, h.store, manifestLinkKey(rt.name, c))
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if !ok {
			writeError(w, http.StatusBadRequest, codeManifestBlobUnknown, "manifest "+string(c)+" not pushed to this repository")
			return
		}
	}

	if err := h.store.Put(ctx, blobKey(d), body, mediaType); err != nil {
		h.internalError(w, r, err)
		return
	}
	if err := h.store.Put(ctx, manifestLinkKey(rt.name, d), nil, ""); err != nil {
		h.internalError(w, r, err)
		return
	}
	if tag != "" {
		if err := h.store.Put(ctx, tagKey(rt.name, tag), []byte(d), "text/plain"); err != nil {
			h.internalError(w, r, err)
			return
		}
	}
	w.Header().Set("Location", "/v2/"+rt.name+"/manifests/"+string(d))
	w.Header().Set("Docker-Content-Digest", string(d))
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// deleteManifest deletes a tag, or a manifest together with the tags
// pointing to it. Garbage collection deletes what is left unreferenced.
func (h *Handler) deleteManifest(w http.ResponseWriter, r *http.Request, rt route) {
	ctx := r.Context()
	d, err := h.resolve(ctx, rt.name, rt.ref)
	if errors.Is(err, errUnknownManifest) {
		writeError(w, http.StatusNotFound, codeManifestUnknown, "manifest unknown")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if _, isDigest := parseDigest(rt.ref); !isDigest {
		if err := h.store.Delete(ctx, tagKey(rt.name, rt.ref)); err != nil {
			h.internalError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	prefix := tagsPrefix(rt.name)
	for info, err := range h.store.List(ctx, prefix, "") {
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		data, _, err := storage.ReadAll(ctx, h.store, info.Key)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			h.internalError(w, r, err)
			return
		}
		if strings.TrimSpace(string(data)) == string(d) {
			if err := h.store.Delete(ctx, info.Key); err != nil {
				h.internalError(w, r, err)
				return
			}
		}
	}
	if err := h.store.Delete(ctx, manifestLinkKey(rt.name, d)); err != nil {
		h.internalError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

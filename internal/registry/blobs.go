package registry

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/enzzc/rade/internal/storage"
)

// presignTTL is how long a redirect to a presigned URL stays usable. The
// client follows it at once; the download itself may take longer.
const presignTTL = 10 * time.Minute

func (h *Handler) serveBlob(w http.ResponseWriter, r *http.Request, rt route) {
	if !allow(w, r, http.MethodGet, http.MethodHead, http.MethodDelete) {
		return
	}
	d, ok := parseDigest(rt.ref)
	if !ok {
		writeError(w, http.StatusBadRequest, codeDigestInvalid, "invalid digest")
		return
	}
	ctx := r.Context()
	linked, err := exists(ctx, h.store, blobLinkKey(rt.name, d))
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if !linked {
		writeError(w, http.StatusNotFound, codeBlobUnknown, "blob unknown to this repository")
		return
	}

	if r.Method == http.MethodDelete {
		// Unlink only: garbage collection deletes the blob once no
		// repository references it.
		if err := h.store.Delete(ctx, blobLinkKey(rt.name, d)); err != nil {
			h.internalError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}

	w.Header().Set("Docker-Content-Digest", string(d))
	if r.Method == http.MethodGet && h.redirect {
		if p, ok := h.store.(storage.Presigner); ok {
			u, err := p.PresignGet(ctx, blobKey(d), presignTTL)
			if err == nil {
				http.Redirect(w, r, u, http.StatusTemporaryRedirect)
				return
			}
			h.log.Warn("presign failed; serving the blob through rade", "digest", d, "err", err)
		}
	}

	if r.Method == http.MethodHead {
		info, err := h.store.Head(ctx, blobKey(d))
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, codeBlobUnknown, "blob missing from storage")
			return
		}
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}

	body, info, err := h.store.Get(ctx, blobKey(d))
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, codeBlobUnknown, "blob missing from storage")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	defer func() { _ = body.Close() }()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, body); err != nil {
		h.log.Warn("blob download interrupted", "digest", d, "err", err)
	}
}

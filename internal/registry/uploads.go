package registry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/enzzc/rade/internal/auth"
	"github.com/enzzc/rade/internal/storage"
)

// An upload's bytes go to a multipart upload at uploads/<id>/data, in
// parts of partSize as they arrive, hashed on the way. Docker and podman
// send a layer in one PATCH; other clients send several, possibly to
// different rade instances, so everything an upload needs between
// requests is in the bucket: the parts so far and the SHA-256 state in
// uploads/<id>/state-<seq>.json, and the bytes after the last part, too
// few for one (S3 parts are at least 5 MiB), in uploads/<id>/tail-<seq>.
// On completion the digest is checked and the object copied to
// blobs/sha256/<hex>; a blob small enough never to have needed a part is
// written there directly.
//
// Each request that changes the upload writes its state under the next
// sequence number, which the Location URL handed to the client carries,
// rather than overwriting one object. Services that are slow to show an
// overwrite still show a new object at once, so the next request never
// reads a stale state.
type upload struct {
	id          string
	Seq         int            `json:"seq"`
	Repo        string         `json:"repo"`
	Started     time.Time      `json:"started"`
	Offset      int64          `json:"offset"`
	MultipartID string         `json:"multipart_id,omitempty"`
	Parts       []storage.Part `json:"parts,omitempty"`
	Hash        []byte         `json:"hash,omitempty"`
	Tail        int            `json:"tail,omitempty"`
}

// uploadIDRE matches the IDs rand.Text makes.
var uploadIDRE = regexp.MustCompile(`^[A-Z2-7]{26}$`)

const blobType = "application/octet-stream"

// clientError is an upload failure caused by the request rather than
// storage.
type clientError struct {
	status  int
	code    string
	message string
}

func (e *clientError) Error() string { return e.message }

func (h *Handler) serveUpload(w http.ResponseWriter, r *http.Request, rt route, claims auth.Claims) {
	if rt.ref == "" {
		if allow(w, r, http.MethodPost) {
			h.startUpload(w, r, rt, claims)
		}
		return
	}
	if !allow(w, r, http.MethodGet, http.MethodPatch, http.MethodPut, http.MethodDelete) {
		return
	}
	u, err := h.loadUpload(r.Context(), rt, r.URL.Query().Get("_seq"))
	if err != nil {
		h.uploadError(w, r, err)
		return
	}
	switch r.Method {
	case http.MethodGet:
		uploadStatus(w, u, http.StatusNoContent)
	case http.MethodPatch:
		h.patchUpload(w, r, u)
	case http.MethodPut:
		h.finishUpload(w, r, u)
	case http.MethodDelete:
		h.discard(r.Context(), u)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *Handler) uploadError(w http.ResponseWriter, r *http.Request, err error) {
	if ce, ok := errors.AsType[*clientError](err); ok {
		writeError(w, ce.status, ce.code, ce.message)
		return
	}
	h.internalError(w, r, err)
}

func (h *Handler) startUpload(w http.ResponseWriter, r *http.Request, rt route, claims auth.Claims) {
	ctx := r.Context()
	q := r.URL.Query()
	if d, ok := parseDigest(q.Get("mount")); ok {
		mounted, err := h.mount(ctx, rt.name, d, q.Get("from"), claims)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if mounted {
			blobCreated(w, rt.name, d)
			return
		}
		// Otherwise fall back to a normal upload, as the spec says.
	}

	u := &upload{id: rand.Text(), Repo: rt.name, Started: time.Now().UTC()}
	if dg := q.Get("digest"); dg != "" {
		// The whole blob in this request.
		d, ok := parseDigest(dg)
		if !ok {
			writeError(w, http.StatusBadRequest, codeDigestInvalid, "invalid digest")
			return
		}
		h.complete(w, r, u, d)
		return
	}
	if err := h.saveUpload(ctx, u); err != nil {
		h.internalError(w, r, err)
		return
	}
	uploadStatus(w, u, http.StatusAccepted)
}

// mount links blob d, held by repository from, into repo. It needs the
// client to be allowed to pull from, and the blob to be linked there.
func (h *Handler) mount(ctx context.Context, repo string, d digest, from string, claims auth.Claims) (bool, error) {
	here, err := exists(ctx, h.store, blobLinkKey(repo, d))
	if err != nil || here {
		return here, err
	}
	if !auth.ValidName(from) || !claims.Can(from, auth.Pull) {
		return false, nil
	}
	there, err := exists(ctx, h.store, blobLinkKey(from, d))
	if err != nil || !there {
		return false, err
	}
	return true, h.store.Put(ctx, blobLinkKey(repo, d), nil, "")
}

func stateKey(id string, seq int) string { return uploadKey(id, fmt.Sprintf("state-%d.json", seq)) }
func tailKey(id string, seq int) string  { return uploadKey(id, fmt.Sprintf("tail-%d", seq)) }

// loadUpload reads the state an upload's Location URL points to.
func (h *Handler) loadUpload(ctx context.Context, rt route, seqParam string) (*upload, error) {
	unknown := &clientError{http.StatusNotFound, codeBlobUploadUnknown, "upload unknown"}
	seq, err := strconv.Atoi(seqParam)
	if !uploadIDRE.MatchString(rt.ref) || err != nil || seq < 1 {
		return nil, unknown
	}
	data, _, err := storage.ReadAll(ctx, h.store, stateKey(rt.ref, seq))
	if errors.Is(err, storage.ErrNotFound) {
		return nil, unknown
	}
	if err != nil {
		return nil, err
	}
	u := &upload{id: rt.ref}
	if err := json.Unmarshal(data, u); err != nil {
		return nil, fmt.Errorf("upload %s: %w", rt.ref, err)
	}
	if u.Repo != rt.name || u.Seq != seq {
		return nil, unknown
	}
	return u, nil
}

// saveUpload writes the upload's state under the next sequence number.
func (h *Handler) saveUpload(ctx context.Context, u *upload) error {
	u.Seq++
	data, err := json.Marshal(u)
	if err != nil {
		return err
	}
	return h.store.Put(ctx, stateKey(u.id, u.Seq), data, "application/json")
}

// uploadStatus answers with where the upload continues and how much of it
// rade has.
func uploadStatus(w http.ResponseWriter, u *upload, status int) {
	w.Header().Set("Location", fmt.Sprintf("/v2/%s/blobs/uploads/%s?_seq=%d", u.Repo, u.id, u.Seq))
	w.Header().Set("Range", fmt.Sprintf("0-%d", max(u.Offset-1, 0)))
	w.Header().Set("Docker-Upload-UUID", u.id)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

func blobCreated(w http.ResponseWriter, repo string, d digest) {
	w.Header().Set("Location", "/v2/"+repo+"/blobs/"+string(d))
	w.Header().Set("Docker-Content-Digest", string(d))
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusCreated)
}

// checkRange rejects a chunk that does not start where the upload is.
// Clients streaming a whole blob in one PATCH send no Content-Range.
func checkRange(r *http.Request, u *upload) error {
	cr := r.Header.Get("Content-Range")
	if cr == "" {
		return nil
	}
	cr = strings.TrimPrefix(strings.TrimPrefix(cr, "bytes "), "bytes=")
	startStr, _, ok := strings.Cut(cr, "-")
	start, err := strconv.ParseInt(startStr, 10, 64)
	if !ok || err != nil {
		return &clientError{http.StatusBadRequest, codeBlobUploadInvalid, "invalid Content-Range"}
	}
	if start != u.Offset {
		return &clientError{http.StatusRequestedRangeNotSatisfiable, codeBlobUploadInvalid,
			fmt.Sprintf("chunk starts at %d, upload is at %d", start, u.Offset)}
	}
	return nil
}

func (h *Handler) patchUpload(w http.ResponseWriter, r *http.Request, u *upload) {
	ctx := r.Context()
	if err := checkRange(r, u); err != nil {
		if ce, ok := errors.AsType[*clientError](err); ok && ce.status == http.StatusRequestedRangeNotSatisfiable {
			w.Header().Set("Range", fmt.Sprintf("0-%d", max(u.Offset-1, 0)))
		}
		h.uploadError(w, r, err)
		return
	}
	buf, hasher, err := h.receive(ctx, u, r.Body)
	if err == nil {
		err = h.park(ctx, u, buf, hasher)
	}
	if err != nil {
		h.uploadError(w, r, err)
		return
	}
	uploadStatus(w, u, http.StatusAccepted)
}

func (h *Handler) finishUpload(w http.ResponseWriter, r *http.Request, u *upload) {
	d, ok := parseDigest(r.URL.Query().Get("digest"))
	if !ok {
		writeError(w, http.StatusBadRequest, codeDigestInvalid, "missing or invalid digest")
		return
	}
	if err := checkRange(r, u); err != nil {
		h.uploadError(w, r, err)
		return
	}
	h.complete(w, r, u, d)
}

// complete takes the request body as the upload's last bytes, checks the
// digest and stores the blob.
func (h *Handler) complete(w http.ResponseWriter, r *http.Request, u *upload, d digest) {
	ctx := r.Context()
	buf, hasher, err := h.receive(ctx, u, r.Body)
	if err == nil {
		err = h.storeBlob(ctx, u, buf, hasher, d)
	}
	if err != nil {
		h.uploadError(w, r, err)
		return
	}
	blobCreated(w, u.Repo, d)
}

// receive reads body into the upload, uploading each full part. It
// returns the bytes not yet in a part, the tail included, and the hash of
// everything received so far.
func (h *Handler) receive(ctx context.Context, u *upload, body io.Reader) ([]byte, hash.Hash, error) {
	hasher := sha256.New()
	if len(u.Hash) > 0 {
		if err := hasher.(encoding.BinaryUnmarshaler).UnmarshalBinary(u.Hash); err != nil {
			return nil, nil, fmt.Errorf("upload %s: hash state: %w", u.id, err)
		}
	}
	buf := make([]byte, 0, h.partSize)
	if u.Tail > 0 {
		tail, _, err := storage.ReadAll(ctx, h.store, tailKey(u.id, u.Seq))
		if err != nil {
			return nil, nil, err
		}
		if len(tail) != u.Tail {
			return nil, nil, fmt.Errorf("upload %s: tail is %d bytes, state says %d", u.id, len(tail), u.Tail)
		}
		buf = append(buf, tail...)
	}
	for {
		n, err := body.Read(buf[len(buf):cap(buf)])
		hasher.Write(buf[len(buf) : len(buf)+n])
		buf = buf[:len(buf)+n]
		u.Offset += int64(n)
		if len(buf) == cap(buf) {
			if err := h.flush(ctx, u, buf); err != nil {
				return nil, nil, err
			}
			buf = buf[:0]
		}
		if err == io.EOF {
			return buf, hasher, nil
		}
		if err != nil {
			return nil, nil, &clientError{http.StatusBadRequest, codeBlobUploadInvalid, "reading request body: " + err.Error()}
		}
	}
}

// flush uploads data as the upload's next part, starting the multipart
// upload if needed.
func (h *Handler) flush(ctx context.Context, u *upload, data []byte) error {
	if len(u.Parts) >= storage.MaxParts {
		return &clientError{http.StatusRequestEntityTooLarge, codeSizeInvalid, "blob too large"}
	}
	key := uploadKey(u.id, "data")
	if u.MultipartID == "" {
		id, err := h.store.CreateMultipart(ctx, key, blobType)
		if err != nil {
			return err
		}
		u.MultipartID = id
	}
	part, err := h.store.UploadPart(ctx, key, u.MultipartID, int32(len(u.Parts)+1), data)
	if err != nil {
		return err
	}
	u.Parts = append(u.Parts, part)
	return nil
}

// park saves an unfinished upload after a chunk: leftover bytes become a
// part if they are enough for one, the tail otherwise. The state and tail
// it replaces are deleted once the new ones are written.
func (h *Handler) park(ctx context.Context, u *upload, buf []byte, hasher hash.Hash) error {
	if len(buf) >= storage.MinPartSize {
		if err := h.flush(ctx, u, buf); err != nil {
			return err
		}
		buf = nil
	}
	oldSeq, oldTail := u.Seq, u.Tail
	if len(buf) > 0 {
		if err := h.store.Put(ctx, tailKey(u.id, oldSeq+1), buf, ""); err != nil {
			return err
		}
	}
	u.Tail = len(buf)
	state, err := hasher.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return err
	}
	u.Hash = state
	if err := h.saveUpload(ctx, u); err != nil {
		return err
	}
	h.deleteQuietly(ctx, u, stateKey(u.id, oldSeq))
	if oldTail > 0 {
		h.deleteQuietly(ctx, u, tailKey(u.id, oldSeq))
	}
	return nil
}

// deleteQuietly deletes an upload's leftover, logging failures: the
// lifecycle rule or garbage collection clears what remains anyway.
func (h *Handler) deleteQuietly(ctx context.Context, u *upload, key string) {
	if err := h.store.Delete(context.WithoutCancel(ctx), key); err != nil {
		h.log.Warn("delete upload leftovers", "upload", u.id, "key", key, "err", err)
	}
}

// storeBlob finishes an upload whose bytes have all arrived: it checks them
// against d, puts the blob at its key unless it is already there, and
// links it to the repository.
func (h *Handler) storeBlob(ctx context.Context, u *upload, buf []byte, hasher hash.Hash, d digest) error {
	if got := "sha256:" + hex.EncodeToString(hasher.Sum(nil)); got != string(d) {
		h.discard(ctx, u)
		return &clientError{http.StatusBadRequest, codeDigestInvalid, "content does not match digest " + string(d)}
	}
	key := blobKey(d)
	have, err := exists(ctx, h.store, key)
	if err != nil {
		return err
	}
	data := uploadKey(u.id, "data")
	switch {
	case u.MultipartID == "":
		if !have {
			if err := h.store.Put(ctx, key, buf, blobType); err != nil {
				return err
			}
		}
	case have:
		// Pushed before, maybe to another repository: keep that copy.
		_ = h.store.AbortMultipart(ctx, data, u.MultipartID)
		u.MultipartID = ""
	default:
		if len(buf) > 0 {
			if err := h.flush(ctx, u, buf); err != nil {
				return err
			}
		}
		if err := h.store.CompleteMultipart(ctx, data, u.MultipartID, u.Parts); err != nil {
			return err
		}
		u.MultipartID = ""
		if err := h.store.Copy(ctx, data, key); err != nil {
			return err
		}
	}
	if err := h.store.Put(ctx, blobLinkKey(u.Repo, d), nil, ""); err != nil {
		return err
	}
	h.discard(ctx, u)
	return nil
}

// discard deletes what an upload left in the bucket.
func (h *Handler) discard(ctx context.Context, u *upload) {
	ctx = context.WithoutCancel(ctx)
	if u.MultipartID != "" {
		if err := h.store.AbortMultipart(ctx, uploadKey(u.id, "data"), u.MultipartID); err != nil && !errors.Is(err, storage.ErrNotFound) {
			h.log.Warn("abort upload", "upload", u.id, "err", err)
		}
	}
	h.deleteQuietly(ctx, u, uploadKey(u.id, "data"))
	if u.Seq > 0 {
		h.deleteQuietly(ctx, u, stateKey(u.id, u.Seq))
		if u.Tail > 0 {
			h.deleteQuietly(ctx, u, tailKey(u.id, u.Seq))
		}
	}
}

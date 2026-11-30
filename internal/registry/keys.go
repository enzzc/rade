package registry

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/enzzc/rade/internal/storage"
)

// digest is a validated "sha256:<hex>" content digest. rade supports only
// SHA-256, as every client uses.
type digest string

var digestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func parseDigest(s string) (digest, bool) {
	if !digestRE.MatchString(s) {
		return "", false
	}
	return digest(s), true
}

func (d digest) hex() string { return strings.TrimPrefix(string(d), "sha256:") }

var tagRE = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)

func validTag(s string) bool { return tagRE.MatchString(s) }

func blobKey(d digest) string       { return "blobs/sha256/" + d.hex() }
func repoPrefix(repo string) string { return "repos/" + repo + "/" }
func blobLinkKey(repo string, d digest) string {
	return repoPrefix(repo) + "_blobs/sha256/" + d.hex()
}
func manifestLinkKey(repo string, d digest) string {
	return repoPrefix(repo) + "_manifests/sha256/" + d.hex()
}
func tagsPrefix(repo string) string    { return repoPrefix(repo) + "_tags/" }
func tagKey(repo, tag string) string   { return tagsPrefix(repo) + tag }
func uploadKey(id, file string) string { return "uploads/" + id + "/" + file }

// exists reports whether key is in the store.
func exists(ctx context.Context, s storage.Storage, key string) (bool, error) {
	_, err := s.Head(ctx, key)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

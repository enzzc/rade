package registry

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (h *Handler) serveTags(w http.ResponseWriter, r *http.Request, rt route) {
	if !allow(w, r, http.MethodGet) {
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	limit := -1
	if n := q.Get("n"); n != "" {
		v, err := strconv.Atoi(n)
		if err != nil || v < 0 {
			writeError(w, http.StatusBadRequest, codeUnsupported, "invalid n")
			return
		}
		limit = v
	}
	last := q.Get("last")
	prefix := tagsPrefix(rt.name)
	after := ""
	if last != "" {
		after = prefix + last
	}

	tags := []string{}
	more := false
	for info, err := range h.store.List(ctx, prefix, after) {
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		tag := strings.TrimPrefix(info.Key, prefix)
		if !validTag(tag) {
			continue
		}
		if limit >= 0 && len(tags) == limit {
			more = true
			break
		}
		tags = append(tags, tag)
	}

	if len(tags) == 0 && last == "" {
		// A repository with no tags still exists if it holds manifests.
		found := false
		for _, err := range h.store.List(ctx, repoPrefix(rt.name)+"_manifests/", "") {
			if err != nil {
				h.internalError(w, r, err)
				return
			}
			found = true
			break
		}
		if !found {
			writeError(w, http.StatusNotFound, codeNameUnknown, "repository unknown")
			return
		}
	}
	if more {
		next := url.Values{"n": {strconv.Itoa(limit)}, "last": {tags[len(tags)-1]}}
		w.Header().Set("Link", `</v2/`+rt.name+`/tags/list?`+next.Encode()+`>; rel="next"`)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Name string   `json:"name"`
		Tags []string `json:"tags"`
	}{rt.name, tags})
}

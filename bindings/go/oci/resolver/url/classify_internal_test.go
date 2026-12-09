package url

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClassify(t *testing.T) {
	tests := []struct {
		name          string
		method        string
		path          string
		wantOperation string
		wantTarget    string
	}{
		{"manifest head", http.MethodHead, "/v2/a/b/manifests/v1", "resolve", "manifest"},
		{"manifest get", http.MethodGet, "/v2/a/b/manifests/sha256:abc", "fetch", "manifest"},
		{"manifest put", http.MethodPut, "/v2/a/b/manifests/v1", "push", "manifest"},
		{"blob head", http.MethodHead, "/v2/a/blobs/sha256:abc", "resolve", "blob"},
		{"blob get", http.MethodGet, "/v2/a/blobs/sha256:abc", "fetch", "blob"},
		{"upload start", http.MethodPost, "/v2/a/blobs/uploads/", "push", "blob"},
		{"upload chunk", http.MethodPatch, "/v2/a/blobs/uploads/uuid", "push", "blob"},
		{"upload finish", http.MethodPut, "/v2/a/blobs/uploads/uuid", "push", "blob"},
		{"tag list", http.MethodGet, "/v2/a/tags/list", "tags", "manifest"},
		{"base", http.MethodGet, "/v2/", "other", "other"},
		{"referrers", http.MethodGet, "/v2/a/referrers/sha256:abc", "other", "other"},
		{"manifest delete", http.MethodDelete, "/v2/a/manifests/v1", "other", "other"},
		{"repository named manifests", http.MethodGet, "/v2/manifests/blobs/sha256:abc", "fetch", "blob"},
		{"repository named blobs", http.MethodHead, "/v2/blobs/manifests/v1", "resolve", "manifest"},
		{"upload status", http.MethodGet, "/v2/a/blobs/uploads/uuid", "other", "other"},
		{"storage redirect", http.MethodGet, "/some/storage/object", "other", "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			operation, target := classify(tt.method, tt.path)
			r.Equal(tt.wantOperation, operation)
			r.Equal(tt.wantTarget, target)
		})
	}
}

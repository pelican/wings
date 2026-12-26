package backup

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The Panel requires a non-empty ETag for every part when completing a backup.
func TestUploadPartRequiresETag(t *testing.T) {
	for _, tag := range []string{"", `"part-1"`} {
		t.Run("etag="+tag, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tag != "" {
					w.Header().Set("ETag", tag)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			uploader := s3FileUploader{client: srv.Client()}
			part := io.NewSectionReader(strings.NewReader("data"), 0, 4)
			got, err := uploader.uploadPart(t.Context(), srv.URL, part, part.Size())
			if tag == "" {
				if err == nil || !strings.Contains(err.Error(), "ETag") {
					t.Fatalf("expected a missing ETag error, got %v", err)
				}
			} else if err != nil || got != tag {
				t.Fatalf("uploadPart returned %q, %v, want %q, nil", got, err, tag)
			}
		})
	}
}

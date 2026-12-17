package localregistry

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestServedRegistryIsReadOnlyAndServesByDigest(t *testing.T) {
	// A generated image: the real ones are only embedded in release builds.
	src, err := random.Image(1024, 2)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag("nettest:v1")
	if err != nil {
		t.Fatal(err)
	}
	var tarData bytes.Buffer
	if err := tarball.Write(tag, src, &tarData); err != nil {
		t.Fatal(err)
	}
	r, err := New(tarData.Bytes(), "nettest:v1")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	ref := PinnedRef(addr, r.ImageTag(), r.Digest())
	if want := addr + "/nettest@" + r.Digest(); ref != want {
		t.Fatalf("PinnedRef = %q, want %q", ref, want)
	}
	img, err := crane.Pull(ref, crane.Insecure)
	if err != nil {
		t.Fatalf("pull by digest: %v", err)
	}
	if _, err := img.Layers(); err != nil {
		t.Fatal(err)
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, path := range []string{"/v2/nettest/blobs/uploads/", "/v2/nettest/manifests/v1", "/v2/nettest/manifests/" + r.Digest()} {
			req, err := http.NewRequest(method, srv.URL+path, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if res.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", method, path, res.StatusCode)
			}
		}
	}
}

func TestPinnedRefNeedsADigest(t *testing.T) {
	if got := PinnedRef("127.0.0.1:5000", "ingressd:v1", ""); got != "" {
		t.Fatalf("PinnedRef without digest = %q, want empty", got)
	}
}

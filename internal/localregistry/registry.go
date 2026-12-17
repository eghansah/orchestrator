// Package localregistry provides a read-only in-memory OCI registry backed by
// go-containerregistry. On startup the embedded ingressd Docker-save tarball is
// pushed into the registry so nerdctl can pull it without a network connection.
package localregistry

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	gcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// Registry wraps the go-containerregistry in-memory OCI registry.
type Registry struct {
	handler  http.Handler
	count    int
	imageTag string // repo:tag the image is served under, e.g. "ingressd:v1.4.0"
	digest   string // manifest digest of the loaded image, e.g. "sha256:…"
}

// New creates an in-memory OCI registry. If tarData is non-nil, the first image
// in the Docker-save tarball is pushed into the registry under imageTag (a
// "repo:tag" reference; defaults to "ingressd:latest" when empty) before
// returning. The image's manifest digest is recorded and exposed via Digest.
func New(tarData []byte, imageTag string) (*Registry, error) {
	if imageTag == "" {
		imageTag = "ingressd:latest"
	}
	h := gcrregistry.New(gcrregistry.WithBlobHandler(gcrregistry.NewInMemoryBlobHandler()))
	r := &Registry{handler: h, imageTag: imageTag}
	if len(tarData) > 0 {
		dig, err := r.loadTar(tarData, imageTag)
		if err != nil {
			return nil, err
		}
		r.digest = dig
		r.count = 1
	}
	return r, nil
}

// Handler returns the read side of the Registry V2 API, the only part that may
// be exposed on a socket. Images are added solely through Load: accepting pushes
// would let any process on this host replace an image the orchestrator runs.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "this registry is read-only", http.StatusMethodNotAllowed)
			return
		}
		r.handler.ServeHTTP(w, req)
	})
}

// PinnedRef returns the reference to pull an embedded image by digest, e.g.
// "127.0.0.1:5000/ingressd@sha256:…". A pull by tag trusts whatever answers on
// the registry port; a pull by digest is verified against the image built into
// this binary. It returns "" when digest is empty.
func PinnedRef(addr, imageTag, digest string) string {
	if digest == "" {
		return ""
	}
	repo, _, _ := strings.Cut(imageTag, ":")
	return addr + "/" + repo + "@" + digest
}

// handlerTransport serves client requests from the registry handler in memory,
// so loading an image never opens a writable port.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	in := req.Clone(req.Context())
	if in.Body == nil {
		in.Body = http.NoBody
	}
	in.RequestURI = in.URL.RequestURI()
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, in)
	res := rec.Result()
	res.Request = req
	return res, nil
}

// ImageCount returns the number of images loaded into the registry.
func (r *Registry) ImageCount() int { return r.count }

// ImageTag returns the "repo:tag" the loaded image is served under.
func (r *Registry) ImageTag() string { return r.imageTag }

// Digest returns the manifest digest of the loaded image ("sha256:…"), or ""
// if no image was loaded. It is content-addressed: identical image bytes yield
// the same digest, so callers can detect content changes across builds.
func (r *Registry) Digest() string { return r.digest }

// Load pushes an additional image tarball into the registry under imageTag and
// returns its manifest digest. Unlike New, it does not update the registry's
// primary imageTag/Digest fields; the caller is responsible for recording the
// returned digest. Returns immediately if tarData is nil.
func (r *Registry) Load(tarData []byte, imageTag string) (digest string, err error) {
	if len(tarData) == 0 {
		return "", nil
	}
	d, err := r.loadTar(tarData, imageTag)
	if err != nil {
		return "", err
	}
	r.count++
	return d, nil
}

// loadTar pushes the first image from tarData into the in-memory registry and
// returns its manifest digest.
func (r *Registry) loadTar(tarData []byte, imageTag string) (string, error) {
	ref, err := name.NewTag("127.0.0.1/"+imageTag, name.Insecure)
	if err != nil {
		return "", fmt.Errorf("parse ref: %w", err)
	}

	img, err := tarball.Image(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(tarData)), nil
	}, nil)
	if err != nil {
		return "", fmt.Errorf("load tarball: %w", err)
	}

	dig, err := img.Digest()
	if err != nil {
		return "", fmt.Errorf("compute digest: %w", err)
	}

	if err := remote.Write(ref, img, remote.WithTransport(handlerTransport{r.handler})); err != nil {
		return "", fmt.Errorf("push image: %w", err)
	}
	return dig.String(), nil
}

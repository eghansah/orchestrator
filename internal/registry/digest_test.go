package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	gcr "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/eghansah/orchestrator/pkg/types"
)

func TestPinImage(t *testing.T) {
	var credentials []string
	handler := gcr.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, _, ok := r.BasicAuth(); ok {
			credentials = append(credentials, user)
		}
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	ref, err := name.ParseReference(host + "/shop:1")
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	want, _ := img.Digest()
	// Credentials for some other registry are not sent here.
	regs := map[string]types.Registry{"other": {URL: "https://registry.example.com", Username: "bob", Password: "secret"}}

	got, err := PinImage(context.Background(), host+"/shop:1", regs, "")
	if err != nil || got != host+"/shop@"+want.String() {
		t.Fatalf("pinned %q, %v", got, err)
	}
	if len(credentials) != 0 {
		t.Errorf("sent credentials of %v", credentials)
	}
	// Already pinned: nothing to look up, even with the registry gone.
	srv.Close()
	if again, err := PinImage(context.Background(), got, regs, ""); err != nil || again != got {
		t.Errorf("by digest: %q, %v", again, err)
	}
	if _, err := PinImage(context.Background(), host+"/shop:1", regs, ""); err == nil {
		t.Error("unreachable registry: no error")
	}
}

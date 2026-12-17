package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/eghansah/orchestrator/pkg/types"
)

// PinImage returns image as repository@digest. An image already given by
// digest is returned unchanged without asking anyone.
//
// Credentials are used only for the configured registry whose host is exactly
// the image's. TLS is verified against the system roots and caBundle.
func PinImage(ctx context.Context, image string, registries map[string]types.Registry, caBundle string) (string, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return "", fmt.Errorf("invalid image %q: %w", image, err)
	}
	if _, ok := ref.(name.Digest); ok {
		return image, nil
	}

	auth := authn.Anonymous
	for _, r := range registries {
		u, err := url.Parse(r.URL)
		if err != nil || r.Username == "" || !strings.EqualFold(u.Host, ref.Context().RegistryStr()) {
			continue
		}
		auth = &authn.Basic{Username: r.Username, Password: r.Password}
		break
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if caBundle != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		roots.AppendCertsFromPEM([]byte(caBundle))
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}

	desc, err := remote.Head(ref, remote.WithContext(ctx), remote.WithAuth(auth), remote.WithTransport(transport))
	if err != nil {
		return "", fmt.Errorf("look up %s: %w", image, err)
	}
	return ref.Context().Name() + "@" + desc.Digest.String(), nil
}

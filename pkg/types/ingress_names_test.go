package types

import "testing"

func TestValidateIngressHostAndPath(t *testing.T) {
	for _, h := range []string{"", "app.example.com", "a_b.local", "*.example.com", "localhost:8080", "xn--bcher-kva.example", "example.com."} {
		if err := ValidateIngressHost(h); err != nil {
			t.Errorf("host %q refused: %v", h, err)
		}
	}
	for _, h := range []string{"a b", "a\nb", "a.com\n  server x 1.2.3.4:80", "a#b", "a\"b", "${HOME}", "-x", "a/b"} {
		if ValidateIngressHost(h) == nil {
			t.Errorf("host %q accepted", h)
		}
	}
	for _, p := range []string{"", "/", "/api/v1", "/a.b_c~d", "/%20x", "/$x", "/a(b)"} {
		if err := ValidateIngressPath(p); err != nil {
			t.Errorf("path %q refused: %v", p, err)
		}
	}
	for _, p := range []string{"api", "/a b", "/a\nbackend x", "/a#", "/a\\", "/a'", "/{x}", "/a\t"} {
		if ValidateIngressPath(p) == nil {
			t.Errorf("path %q accepted", p)
		}
	}
}

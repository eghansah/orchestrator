package localregistry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// TestEmbeddedImagePlatforms checks every committed image tar declares the
// platform of the directory it lives in, so a release can never embed one
// architecture's images in another architecture's binary.
func TestEmbeddedImagePlatforms(t *testing.T) {
	tars, err := filepath.Glob(filepath.Join("images", archGlob(), "*.tar"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tars) == 0 {
		t.Skip("no embedded image tars present")
	}
	for _, path := range tars {
		arch := filepath.Base(filepath.Dir(path))
		img, err := tarball.ImageFromPath(path, nil)
		if err != nil {
			t.Errorf("%s: open image: %v", path, err)
			continue
		}
		cfg, err := img.ConfigFile()
		if err != nil {
			t.Errorf("%s: read config: %v", path, err)
			continue
		}
		if cfg.OS != "linux" || cfg.Architecture != arch {
			t.Errorf("%s: platform %s/%s, want linux/%s", path, cfg.OS, cfg.Architecture, arch)
		}
	}
}

// TestEveryArchHasEveryImage keeps per-architecture directories complete:
// an architecture with some tars must have all of them.
func TestEveryArchHasEveryImage(t *testing.T) {
	dirs, _ := filepath.Glob(filepath.Join("images", archGlob()))
	for _, dir := range dirs {
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			continue
		}
		for _, name := range []string{"ingressd.tar", "meshrouterd.tar", "nettest.tar"} {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				t.Errorf("%s is missing %s", dir, name)
			}
		}
	}
}

// archGlob limits both checks to $EMBED_IMAGE_ARCH when set (the Makefile's
// per-architecture release rules), so a parallel build of another
// architecture that is still writing its tars cannot fail this one.
func archGlob() string {
	if arch := os.Getenv("EMBED_IMAGE_ARCH"); arch != "" {
		return arch
	}
	return "*"
}

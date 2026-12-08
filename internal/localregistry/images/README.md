# Embedded system images

`orchestrator-full` and release builds embed these container images (via
`go:embed`, behind the `with_*_image` build tags) so a node needs no
registry or internet access to run its system containers.

Each architecture has its own directory, and the Go file that embeds an
image is selected by GOARCH (`embed_<image>_<arch>.go`), so a binary can only
ever embed images built for its own architecture:

    images/amd64/{ingressd,meshrouterd,nettest,secret-fetcher}.tar
    images/arm64/{ingressd,meshrouterd,nettest,secret-fetcher}.tar

The tars are committed. They are rebuilt and committed only when cutting a
release tag (a dedicated "Rebuild embedded images for vX.Y.Z" commit), not
during routine development builds. A tagged build for an architecture whose
tars are missing fails to compile rather than embedding another
architecture's images.

`go test ./internal/localregistry/` checks that every tar present here
declares the platform of the directory it is in.

## Building

    make release                 # rebuilds every arch's tars, verifies, packages
    make images                  # host arch only, builds missing tars
    make images REBUILD_IMAGES=1 # host arch, rebuild from source
    make check-image-platforms   # verify committed tars (ARCH=<arch> for one)

Outside `make release`/`make offline-release`, existing tars are used as
committed, so `make build` never rewrites them. `make -j release` is safe:
each architecture writes its own tars (via a temp file and rename), its own
intermediate binaries under `dist/build/<arch>/`, and its own staging dir.

Requirements:

- `meshrouterd` and `nettest` are built with the pure-Go `cmd/build-image`
  tool and need only the Go toolchain, for either architecture.
- `ingressd` uses `docker build --platform linux/<arch>`. Building the arm64
  image on an amd64 host needs a Docker builder that supports linux/arm64
  (QEMU binfmt via `docker run --privileged --rm tonistiigi/binfmt --install
  arm64`, or a remote/native arm64 buildx builder).
- Booting an arm64 release on real arm64 hardware is not exercised by the
  automated checks; the platform check only verifies image metadata.

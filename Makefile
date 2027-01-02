VERSION   := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS   := -s -w -extldflags '-static' -X main.version=$(VERSION)
DIST      := dist
PLATFORMS := linux/amd64 linux/arm64

ORCHESTRATOR_SRCS    := $(shell find cmd/orchestrator internal pkg -name '*.go') go.mod go.sum
CTL_SRCS             := $(shell find cmd/ctl internal pkg -name '*.go') go.mod go.sum
INGRESSD_SRCS        := $(shell find cmd/ingressd internal pkg -name '*.go') go.mod go.sum
PROXYD_SRCS          := $(shell find cmd/proxyd internal pkg -name '*.go') go.mod go.sum
MESHROUTERD_SRCS     := $(shell find cmd/meshrouterd internal pkg -name '*.go') go.mod go.sum
NETTEST_SRCS         := $(shell find cmd/nettest internal pkg -name '*.go') go.mod go.sum
FETCHER_SRCS         := $(shell find cmd/secret-fetcher -name '*.go') go.mod
MTLSPROXY_SRCS       := $(shell find cmd/mtlsproxy internal pkg -name '*.go') go.mod go.sum
HAPROXY_IMAGE        := haproxy:3.0-alpine
# Embedded system images, one directory per architecture (see
# internal/localregistry/images/README.md). images_for,<arch> lists the tars
# a binary for <arch> embeds; each architecture's tars and intermediate
# binaries have their own paths, so builds for different architectures can
# run in any order or in parallel without overwriting each other's inputs.
RELEASE_ARCHES := amd64 arm64
HOST_ARCH      := $(shell go env GOARCH)
IMAGES_DIR     := internal/localregistry/images
IMAGE_NAMES    := ingressd meshrouterd nettest secret-fetcher mtlsproxy
images_for      = $(foreach n,$(IMAGE_NAMES),$(IMAGES_DIR)/$(1)/$(n).tar)
EMBED_TAGS     := with_ingressd_image,with_meshrouterd_image,with_nettest_image,with_fetcher_image,with_mtlsproxy_image
# The tars are committed and rebuilt only when cutting a release: under
# `make release`/`offline-release` (or REBUILD_IMAGES=1) they track their
# sources; otherwise an existing tar is used as committed and only a missing
# one is built.
ifneq ($(filter release offline-release,$(MAKECMDGOALS)),)
REBUILD_IMAGES := 1
endif
image_deps      = $(if $(REBUILD_IMAGES),$(1))

# Web UI: vite writes to internal/webui/dist, which is embedded into the
# orchestrator binary. index.html is the rule's stamp file.
WEB_SRCS   := $(shell find web/src -type f) \
              web/index.html web/package.json web/package-lock.json \
              web/tsconfig.json web/vite.config.ts
WEBUI_DIST := internal/webui/dist/index.html

# ── Air-gapped install vendoring ────────────────────────────────────────────
# nerdctl-full bundles containerd, runc, CNI plugins, rootlesskit,
# slirp4netns, bypass4netns, tini, and containerd-rootless-setuptool.sh —
# everything install.sh needs to set up rootless nerdctl on a target machine
# with no internet access. Fetched here (on a machine that HAS internet) and
# checked against a checksum pinned in mk/nerdctl-checksums.mk, not one
# fetched over the same channel as the artifact.
NERDCTL_VERSION     := 2.3.4
NERDCTL_RELEASE_URL := https://github.com/containerd/nerdctl/releases/download/v$(NERDCTL_VERSION)
NERDCTL_FULL_AMD64  := nerdctl-full-$(NERDCTL_VERSION)-linux-amd64.tar.gz
NERDCTL_FULL_ARM64  := nerdctl-full-$(NERDCTL_VERSION)-linux-arm64.tar.gz
VENDOR_DIR          := $(DIST)/vendor
include mk/nerdctl-checksums.mk

OPENBAO_VERSION     := 2.7.3
OPENBAO_RELEASE_URL := https://github.com/openbao/openbao/releases/download/v$(OPENBAO_VERSION)
OPENBAO_AMD64       := openbao_$(OPENBAO_VERSION)_linux_amd64.tar.gz
include mk/openbao-checksums.mk

.PHONY: all build web images registry-image meshrouterd-image nettest-image secret-fetcher-image mtlsproxy-image release check-image-platforms vendor-nerdctl offline-release installer test-installer clean

# ── Local build ───────────────────────────────────────────────────────────────

all: build

build: $(DIST)/orchestrator $(DIST)/ctl $(DIST)/ingressd $(DIST)/proxyd $(DIST)/meshrouterd $(DIST)/nettest $(DIST)/orchestrator-full

$(DIST)/orchestrator: $(ORCHESTRATOR_SRCS) $(WEBUI_DIST)
	@mkdir -p $(DIST)
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $@ ./cmd/orchestrator

$(DIST)/orchestrator-full: $(ORCHESTRATOR_SRCS) $(WEBUI_DIST) $(call images_for,$(HOST_ARCH))
	@mkdir -p $(DIST)
	CGO_ENABLED=0 go build -tags $(EMBED_TAGS) \
	  -ldflags "$(LDFLAGS)" -o $@ ./cmd/orchestrator

$(DIST)/ctl: $(CTL_SRCS)
	@mkdir -p $(DIST)
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $@ ./cmd/ctl

$(DIST)/ingressd: $(INGRESSD_SRCS)
	@mkdir -p $(DIST)
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $@ ./cmd/ingressd

$(DIST)/proxyd: $(PROXYD_SRCS)
	@mkdir -p $(DIST)
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $@ ./cmd/proxyd

$(DIST)/meshrouterd: $(MESHROUTERD_SRCS)
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux go build -ldflags "$(LDFLAGS)" -o $@ ./cmd/meshrouterd

$(DIST)/nettest: $(NETTEST_SRCS)
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux go build -ldflags "$(LDFLAGS)" -o $@ ./cmd/nettest

# ── Web UI ────────────────────────────────────────────────────────────────────

web: $(WEBUI_DIST)

$(WEBUI_DIST): $(WEB_SRCS)
	cd web && npm run build

# ── Registry images ───────────────────────────────────────────────────────────
# Pattern rules: % is the target architecture. Each writes to a temp file
# and renames, so an interrupted build never leaves a truncated tar behind.

# ingressd image: haproxy base, built with Docker (buildx/QEMU for foreign arches)
$(IMAGES_DIR)/%/ingressd.tar: $(call image_deps,$(INGRESSD_SRCS))
	@mkdir -p $(@D)
	docker build --platform linux/$* -t ingressd:linux-$* -f cmd/ingressd/Dockerfile .
	docker save ingressd:linux-$* -o $@.tmp
	mv $@.tmp $@

# meshrouterd image: scratch base, built with the pure-Go build-image tool
$(IMAGES_DIR)/%/meshrouterd.tar: $(call image_deps,$(MESHROUTERD_SRCS))
	@mkdir -p $(@D) $(DIST)/build/$*
	CGO_ENABLED=0 GOOS=linux GOARCH=$* go build -ldflags "$(LDFLAGS)" \
	  -o $(DIST)/build/$*/meshrouterd ./cmd/meshrouterd
	go run ./cmd/build-image \
	  --binary $(DIST)/build/$*/meshrouterd --base scratch \
	  --binary-dest /meshrouterd --entrypoint /meshrouterd \
	  --dirs data/mesh,data/proxy,etc --files etc/passwd,etc/group \
	  --tag meshrouterd:$(VERSION) \
	  --platform linux/$* --output $@.tmp
	mv $@.tmp $@

# nettest image: scratch base, the throwaway connectivity-test probe run by
# the network troubleshooter. No bind-mount targets needed (no data volumes).
$(IMAGES_DIR)/%/nettest.tar: $(call image_deps,$(NETTEST_SRCS))
	@mkdir -p $(@D) $(DIST)/build/$*
	CGO_ENABLED=0 GOOS=linux GOARCH=$* go build -ldflags "$(LDFLAGS)" \
	  -o $(DIST)/build/$*/nettest ./cmd/nettest
	go run ./cmd/build-image \
	  --binary $(DIST)/build/$*/nettest --base scratch \
	  --binary-dest /nettest --entrypoint /nettest \
	  --files etc/passwd,etc/group \
	  --tag nettest:$(VERSION) \
	  --platform linux/$* --output $@.tmp
	mv $@.tmp $@

# secret-fetcher image: scratch base, run once before a service with declared
# secrets starts. It trusts only the CA it is given, so no CA bundle is added.
$(IMAGES_DIR)/%/secret-fetcher.tar: $(call image_deps,$(FETCHER_SRCS))
	@mkdir -p $(@D) $(DIST)/build/$*
	CGO_ENABLED=0 GOOS=linux GOARCH=$* go build -ldflags "$(LDFLAGS)" \
	  -o $(DIST)/build/$*/secret-fetcher ./cmd/secret-fetcher
	go run ./cmd/build-image \
	  --binary $(DIST)/build/$*/secret-fetcher --base scratch \
	  --binary-dest /secret-fetcher --entrypoint /secret-fetcher \
	  --dirs run/fetcher,run/secrets,run/helper --files etc/passwd,etc/group \
	  --tag secret-fetcher:$(VERSION) \
	  --platform linux/$* --output $@.tmp
	mv $@.tmp $@

# workload mTLS proxy: HAProxy base plus cmd/mtlsproxy
$(IMAGES_DIR)/%/mtlsproxy.tar: $(call image_deps,$(MTLSPROXY_SRCS))
	@mkdir -p $(@D) $(DIST)/build/$*
	CGO_ENABLED=0 GOOS=linux GOARCH=$* go build -ldflags "$(LDFLAGS)" \
	  -o $(DIST)/build/$*/mtlsproxy ./cmd/mtlsproxy
	go run ./cmd/build-image \
	  --binary $(DIST)/build/$*/mtlsproxy --base $(HAPROXY_IMAGE) \
	  --binary-dest /mtlsproxy --entrypoint /mtlsproxy \
	  --dirs etc/mtls,run/mtls \
	  --tag mtlsproxy:$(VERSION) \
	  --platform linux/$* --output $@.tmp
	mv $@.tmp $@

# Host-architecture convenience targets.
images: $(call images_for,$(HOST_ARCH))
registry-image: $(IMAGES_DIR)/$(HOST_ARCH)/ingressd.tar
meshrouterd-image: $(IMAGES_DIR)/$(HOST_ARCH)/meshrouterd.tar
nettest-image: $(IMAGES_DIR)/$(HOST_ARCH)/nettest.tar
secret-fetcher-image: $(IMAGES_DIR)/$(HOST_ARCH)/secret-fetcher.tar
mtlsproxy-image: $(IMAGES_DIR)/$(HOST_ARCH)/mtlsproxy.tar

# Fails if a tar declares a platform other than its directory's, or an
# architecture's set is incomplete. ARCH=<arch> limits the check to one
# architecture (used by each release rule, so parallel arches don't race).
check-image-platforms:
	EMBED_IMAGE_ARCH=$(ARCH) go test -count=1 -run 'TestEmbeddedImagePlatforms|TestEveryArchHasEveryImage' ./internal/localregistry/

# ── Release ───────────────────────────────────────────────────────────────────
# Also produces the standalone client, dist/ctl-<version>-<os>-<arch>, for each
# of CTL_PLATFORMS: one static file that scripts/get-ctl.sh downloads, for a
# laptop that drives a cluster without running a node. Windows is not built:
# ctl keeps its token in a 0600 file, which Windows does not enforce.
CTL_PLATFORMS     := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
CTL_RELEASE_FILES := $(foreach p,$(CTL_PLATFORMS),$(DIST)/ctl-$(VERSION)-$(word 1,$(subst /, ,$(p)))-$(word 2,$(subst /, ,$(p))))

# Produces dist/orchestrator-<version>-linux-<arch>.tar.gz for each arch in
# RELEASE_ARCHES plus dist/checksums.sha256. Each arch embeds only its own
# images and stages in its own directory, so `make -j release` is safe.

release: $(DIST)/checksums.sha256

$(DIST)/checksums.sha256: $(foreach a,$(RELEASE_ARCHES),$(DIST)/orchestrator-$(VERSION)-linux-$(a).tar.gz) $(CTL_RELEASE_FILES)
	cd $(DIST) && sha256sum orchestrator-$(VERSION)-*.tar.gz ctl-$(VERSION)-* > checksums.sha256
	@echo ""
	@echo "Release artifacts in $(DIST)/:"
	@ls -lh $(DIST)/
	@echo ""
	@cat $(DIST)/checksums.sha256

define release_rule
$(DIST)/orchestrator-$(VERSION)-linux-$(1).tar.gz: $(ORCHESTRATOR_SRCS) $(CTL_SRCS) $(PROXYD_SRCS) $(WEBUI_DIST) $(call images_for,$(1)) scripts/install.sh scripts/uninstall.sh scripts/prepare-host.sh scripts/install-openbao.sh scripts/openbao-workload-setup.sh
	$(MAKE) --no-print-directory check-image-platforms ARCH=$(1)
	@rm -rf $(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)
	@mkdir -p $(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(1) go build -tags $(EMBED_TAGS) -ldflags "$(LDFLAGS)" \
		-o $(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)/orchestrator ./cmd/orchestrator
	CGO_ENABLED=0 GOOS=linux GOARCH=$(1) go build -ldflags "$(LDFLAGS)" \
		-o $(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)/ctl ./cmd/ctl
	CGO_ENABLED=0 GOOS=linux GOARCH=$(1) go build -ldflags "$(LDFLAGS)" \
		-o $(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)/proxyd ./cmd/proxyd
	cp README.md docs/deploy.md docs/production.md docs/install.md docs/openbao-setup.md \
		scripts/install.sh scripts/uninstall.sh scripts/prepare-host.sh scripts/install-openbao.sh scripts/openbao-workload-setup.sh \
		$(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)/
	chmod +x $(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)/install.sh $(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)/uninstall.sh
	tar -czf $$@ -C $(DIST)/tmp orchestrator-$(VERSION)-linux-$(1)
	rm -rf $(DIST)/tmp/orchestrator-$(VERSION)-linux-$(1)
endef
$(foreach a,$(RELEASE_ARCHES),$(eval $(call release_rule,$(a))))

define ctl_rule
$(DIST)/ctl-$(VERSION)-$(1)-$(2): $(CTL_SRCS)
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=$(1) GOARCH=$(2) go build -ldflags "-s -w -X main.version=$(VERSION)" -o $$@ ./cmd/ctl
endef
$(foreach p,$(CTL_PLATFORMS),$(eval $(call ctl_rule,$(word 1,$(subst /, ,$(p))),$(word 2,$(subst /, ,$(p))))))

# ── Air-gapped offline release ──────────────────────────────────────────────
# Produces dist/orchestrator-offline-<version>-<os>-<arch>.tar.gz: the same
# contents as the regular release tarball, plus a vendored nerdctl-full
# bundle so install.sh can set up rootless containerd/nerdctl on a target
# machine with zero network access. See docs/install.md.

$(VENDOR_DIR)/$(NERDCTL_FULL_AMD64):
	@mkdir -p $(VENDOR_DIR)
	curl -fL --retry 3 -o $@.tmp $(NERDCTL_RELEASE_URL)/$(NERDCTL_FULL_AMD64)
	echo "$(NERDCTL_SHA256_AMD64)  $@.tmp" | sha256sum -c -
	mv $@.tmp $@

$(VENDOR_DIR)/$(NERDCTL_FULL_ARM64):
	@mkdir -p $(VENDOR_DIR)
	curl -fL --retry 3 -o $@.tmp $(NERDCTL_RELEASE_URL)/$(NERDCTL_FULL_ARM64)
	echo "$(NERDCTL_SHA256_ARM64)  $@.tmp" | sha256sum -c -
	mv $@.tmp $@

vendor-nerdctl: $(VENDOR_DIR)/$(NERDCTL_FULL_AMD64) $(VENDOR_DIR)/$(NERDCTL_FULL_ARM64)

offline-release: $(DIST)/checksums-offline.sha256

$(DIST)/checksums-offline.sha256: \
    $(DIST)/orchestrator-offline-$(VERSION)-linux-amd64.tar.gz \
    $(DIST)/orchestrator-offline-$(VERSION)-linux-arm64.tar.gz
	cd $(DIST) && sha256sum orchestrator-offline-*.tar.gz > checksums-offline.sha256
	@echo ""
	@echo "Offline release artifacts in $(DIST)/:"
	@ls -lh $(DIST)/orchestrator-offline-*.tar.gz
	@echo ""
	@cat $(DIST)/checksums-offline.sha256

$(DIST)/orchestrator-offline-$(VERSION)-linux-amd64.tar.gz: \
    $(DIST)/orchestrator-$(VERSION)-linux-amd64.tar.gz \
    $(VENDOR_DIR)/$(NERDCTL_FULL_AMD64) docs/install.md
	@rm -rf $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-amd64
	@mkdir -p $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-amd64
	tar -xzf $(DIST)/orchestrator-$(VERSION)-linux-amd64.tar.gz \
		-C $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-amd64 --strip-components=1
	cp $(VENDOR_DIR)/$(NERDCTL_FULL_AMD64) \
		$(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-amd64/nerdctl-full-linux-amd64.tar.gz
	cp docs/install.md $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-amd64/
	tar -czf $@ -C $(DIST)/tmp orchestrator-offline-$(VERSION)-linux-amd64
	rm -rf $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-amd64

$(DIST)/orchestrator-offline-$(VERSION)-linux-arm64.tar.gz: \
    $(DIST)/orchestrator-$(VERSION)-linux-arm64.tar.gz \
    $(VENDOR_DIR)/$(NERDCTL_FULL_ARM64) docs/install.md
	@rm -rf $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-arm64
	@mkdir -p $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-arm64
	tar -xzf $(DIST)/orchestrator-$(VERSION)-linux-arm64.tar.gz \
		-C $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-arm64 --strip-components=1
	cp $(VENDOR_DIR)/$(NERDCTL_FULL_ARM64) \
		$(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-arm64/nerdctl-full-linux-arm64.tar.gz
	cp docs/install.md $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-arm64/
	tar -czf $@ -C $(DIST)/tmp orchestrator-offline-$(VERSION)-linux-arm64
	rm -rf $(DIST)/tmp/orchestrator-offline-$(VERSION)-linux-arm64

# ── Installer zip ───────────────────────────────────────────────────────────
# dist/orchestrator-installer-<version>-linux-amd64.zip: the release contents
# plus nerdctl-full, OpenBao, prepare-host.sh and the OpenBao scripts. Unlike
# offline-release it uses the committed image tars (no Docker needed).

$(VENDOR_DIR)/$(OPENBAO_AMD64):
	@mkdir -p $(VENDOR_DIR)
	curl -fL --retry 3 -o $@.tmp $(OPENBAO_RELEASE_URL)/$(OPENBAO_AMD64)
	echo "$(OPENBAO_SHA256_AMD64)  $@.tmp" | sha256sum -c -
	mv $@.tmp $@

INSTALLER_NAME := orchestrator-installer-$(VERSION)-linux-amd64

installer: $(DIST)/$(INSTALLER_NAME).zip

$(DIST)/$(INSTALLER_NAME).zip: \
    $(DIST)/orchestrator-$(VERSION)-linux-amd64.tar.gz \
    $(VENDOR_DIR)/$(NERDCTL_FULL_AMD64) $(VENDOR_DIR)/$(OPENBAO_AMD64) \
    scripts/prepare-host.sh scripts/install-openbao.sh scripts/openbao-workload-setup.sh docs/install.md docs/openbao-setup.md
	@rm -rf $(DIST)/tmp/$(INSTALLER_NAME) $@
	@mkdir -p $(DIST)/tmp/$(INSTALLER_NAME)
	tar -xzf $< -C $(DIST)/tmp/$(INSTALLER_NAME) --strip-components=1
	cp $(VENDOR_DIR)/$(NERDCTL_FULL_AMD64) $(DIST)/tmp/$(INSTALLER_NAME)/nerdctl-full-linux-amd64.tar.gz
	cp $(VENDOR_DIR)/$(OPENBAO_AMD64) $(DIST)/tmp/$(INSTALLER_NAME)/openbao-linux-amd64.tar.gz
	cp scripts/prepare-host.sh scripts/install-openbao.sh scripts/openbao-workload-setup.sh docs/install.md docs/openbao-setup.md \
		$(DIST)/tmp/$(INSTALLER_NAME)/
	cd $(DIST)/tmp && zip -qr ../$(INSTALLER_NAME).zip $(INSTALLER_NAME)
	cd $(DIST) && sha256sum $(INSTALLER_NAME).zip > $(INSTALLER_NAME).zip.sha256
	rm -rf $(DIST)/tmp/$(INSTALLER_NAME)

# Installs the newest dist/ installer zip on a fresh QEMU/KVM VM (Debian 12 by
# default; DISTRO=ubuntu2404) and checks that the services come up. Needs
# qemu, genisoimage and /dev/kvm; no root. Run `make installer` first.
test-installer:
	scripts/vmtest/run.sh $(INSTALLER_ZIP)

# ── Housekeeping ──────────────────────────────────────────────────────────────
# `clean` wipes dist/ including the vendored nerdctl-full cache, so the next
# offline-release re-downloads it (~150-250MB/arch). That's intentional —
# clean is for a full reset, not routine iteration.

clean:
	rm -rf $(DIST)/

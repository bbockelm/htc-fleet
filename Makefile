# Builds and packages htc-fleetd and htc-zygote. See docs/releasing.md.

GO      ?= go
NPM     ?= npm
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null)
MODULE  := $(shell $(GO) list -m)
LDFLAGS := -s -w -X $(MODULE)/version.Version=$(VERSION) -X $(MODULE)/version.Commit=$(COMMIT)
GOBUILD := CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)"
# The release's Mac package, and its MSI and setup program for Windows, which
# htc-fleetd serves: their files, and true if they are signed. The MSI and
# the setup program are signed together. The release workflow sets them.
# make fleetd embeds them, and make rpm, make deb and make stage-packages put
# them in the packages directory. htc-fleetd is built with their names and
# SHA-256.
MAC_PACKAGE            ?=
MAC_PACKAGE_SIGNED     ?=
WINDOWS_PACKAGE        ?=
WINDOWS_PACKAGE_SIGNED ?=
WINDOWS_SETUP          ?=
INSTALLERS := $(MAC_PACKAGE) $(WINDOWS_PACKAGE) $(WINDOWS_SETUP)
SHA256SUM  := $(shell command -v sha256sum 2>/dev/null || echo shasum -a 256)
sha256of    = $(firstword $(shell $(SHA256SUM) "$(1)"))
MAC_LDFLAGS = $(if $(MAC_PACKAGE),-X $(MODULE)/internal/fleetd/builds.MacName=$(notdir $(MAC_PACKAGE)) \
	-X $(MODULE)/internal/fleetd/builds.MacSHA256=$(call sha256of,$(MAC_PACKAGE)) -X $(MODULE)/internal/fleetd/builds.MacSigned=$(MAC_PACKAGE_SIGNED))
WINDOWS_LDFLAGS = $(if $(WINDOWS_PACKAGE),-X $(MODULE)/internal/fleetd/builds.WindowsName=$(notdir $(WINDOWS_PACKAGE)) \
	-X $(MODULE)/internal/fleetd/builds.WindowsSHA256=$(call sha256of,$(WINDOWS_PACKAGE)) -X $(MODULE)/internal/fleetd/builds.WindowsSigned=$(WINDOWS_PACKAGE_SIGNED))
SETUP_LDFLAGS = $(if $(WINDOWS_SETUP),-X $(MODULE)/internal/fleetd/builds.WindowsSetupName=$(notdir $(WINDOWS_SETUP)) \
	-X $(MODULE)/internal/fleetd/builds.WindowsSetupSHA256=$(call sha256of,$(WINDOWS_SETUP)))
FLEETD_BUILD = CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS) $(MAC_LDFLAGS) $(WINDOWS_LDFLAGS) $(SETUP_LDFLAGS)"
# For programs that run during the build, whatever GOOS and GOARCH say.
HOSTGO  := env -u GOOS -u GOARCH

# What hosts run. htc-fleetd serves these builds.
ZYGOTE_ARCHES := amd64 arm64
ZYGOTE_DIR    := bin/zygote
UPDATE        := bin/update.json

# What to build htc-fleetd for.
GOOS   ?= $(shell $(GO) env GOOS)
GOARCH ?= $(shell $(GO) env GOARCH)
export GOOS GOARCH

WEB_OUT  := web/out
WEB_DIST := internal/fleetd/webui/dist
BUILDS   := internal/fleetd/builds/staged

.PHONY: all build tools zygote dev-update web stage-web stage-zygote check-installers fleetd fleetd-files \
	test race e2e rpm deb zygote-packages stage-packages mac-pkg windows clean

all: build

# For development: no web interface and no host builds inside.
build:
	$(GOBUILD) -o bin/ ./cmd/...

tools:
	$(HOSTGO) $(GOBUILD) -o bin/tools/htc-release ./cmd/htc-release

zygote:
	@mkdir -p $(ZYGOTE_DIR)
	set -e; for arch in $(ZYGOTE_ARCHES); do \
		GOOS=linux GOARCH=$$arch $(GOBUILD) -o $(ZYGOTE_DIR)/htc-zygote-linux-$$arch ./cmd/htc-zygote; \
	done

# An update signed with a key made on the spot, for tests. A release has one
# from the workflow's signing job. With UPDATE_PACKAGES, a directory such as
# $(PKG_DIR), it also lists the htc-zygote packages there.
UPDATE_PACKAGES ?=
dev-update: tools
	rm -rf bin/dev-key && mkdir -p bin/dev-key
	bin/tools/htc-release keygen bin/dev-key/key
	bin/tools/htc-release sign-update -key bin/dev-key/key -version "$(VERSION)" -epoch 0 \
		$(if $(UPDATE_PACKAGES),-packages $(UPDATE_PACKAGES)) $(ZYGOTE_DIR) > $(UPDATE)

web:
	cd web && $(NPM) ci && NODE_ENV=production $(NPM) run build

stage-web:
	@test -f $(WEB_OUT)/index.html || { echo "no $(WEB_OUT); run make web"; exit 1; }
	rm -rf $(WEB_DIST) && cp -R $(WEB_OUT) $(WEB_DIST)

stage-zygote: check-installers
	@test -s $(UPDATE) || { echo "no $(UPDATE); run make dev-update"; exit 1; }
	rm -rf $(BUILDS)/*.gz $(BUILDS)/update.json $(BUILDS)/packages
	set -e; for arch in $(ZYGOTE_ARCHES); do \
		gzip -9 -n -c $(ZYGOTE_DIR)/htc-zygote-linux-$$arch > $(BUILDS)/htc-zygote-linux-$$arch.gz; \
	done
	cp $(UPDATE) $(BUILDS)/update.json
	$(if $(strip $(INSTALLERS)),mkdir -p $(BUILDS)/packages && cp $(INSTALLERS) $(BUILDS)/packages/)

check-installers:
	@for f in $(INSTALLERS); do test -s "$$f" || { echo "no $$f"; exit 1; }; done

# One file with everything in it, for the tarball.
fleetd: stage-web stage-zygote
	$(FLEETD_BUILD) -tags "embed_frontend embed_zygote" -o dist/single/$(GOOS)-$(GOARCH)/htc-fleetd ./cmd/htc-fleetd

# The host builds are files beside this one, for packages and the container.
fleetd-files: stage-web check-installers
	$(FLEETD_BUILD) -tags "embed_frontend package_files" -o dist/files/$(GOOS)-$(GOARCH)/htc-fleetd ./cmd/htc-fleetd

test:
	$(HOSTGO) $(GO) test ./...

race:
	$(HOSTGO) $(GO) test -race ./...

e2e:
	$(HOSTGO) $(GO) test -tags e2e -count=1 -timeout 60m -v ./e2e

# make rpm and make deb package the programs of PKG_NAMES for linux/PKG_ARCH,
# from what "make zygote" and, for htc-fleetd, "make fleetd-files GOOS=linux"
# and the update left. nfpm is pinned in .github/tools:
#   (cd .github/tools && GOWORK=off go build -o "$HOME/go/bin/nfpm" github.com/goreleaser/nfpm/v2/cmd/nfpm)
NFPM           ?= nfpm
PKG_ARCH       ?= $(shell $(GO) env GOHOSTARCH)
PKG_DIR        ?= dist/packages
PKG_MAINTAINER ?= Brian Bockelman <bbockelman@morgridge.org>
PKG_VENDOR     ?= HTCondor / PATh
PKG_NAMES      ?= htc-fleetd htc-zygote
# nfpm does not expand variables in contents.src, so packaging/*.yaml have this
# path too.
PKG_STAGE      := packaging/staging

define package
	@command -v $(NFPM) >/dev/null || { echo "no nfpm; see the Makefile"; exit 1; }
	rm -rf $(PKG_STAGE) && mkdir -p $(PKG_STAGE)/share $(PKG_DIR)
	install -d -m 755 $(PKG_STAGE)/share/packages
	cp $(ZYGOTE_DIR)/htc-zygote-linux-$(PKG_ARCH) $(PKG_STAGE)/htc-zygote
	$(if $(filter htc-fleetd,$(PKG_NAMES)),cp dist/files/linux-$(PKG_ARCH)/htc-fleetd $(PKG_STAGE)/ && \
		cp $(ZYGOTE_DIR)/htc-zygote-linux-* $(UPDATE) $(PKG_STAGE)/share/)
	$(if $(and $(filter htc-fleetd,$(PKG_NAMES)),$(strip $(INSTALLERS))),install -m 644 $(INSTALLERS) $(PKG_STAGE)/share/packages/)
	cat keys/ci.pub keys/offline.pub > $(PKG_STAGE)/release-keys
	$(HOSTGO) $(GO) run ./cmd/htc-zygote package-files $(PKG_STAGE)/units
	set -e; set -- $$(packaging/version.sh "$(VERSION)"); \
	for name in $(PKG_NAMES); do \
		PKG_VERSION=$$1 PKG_RELEASE=$$2 PKG_ARCH=$(PKG_ARCH) \
		PKG_MAINTAINER="$(PKG_MAINTAINER)" PKG_VENDOR="$(PKG_VENDOR)" \
			$(NFPM) package --config packaging/$$name.yaml --packager $(1) --target $(PKG_DIR); \
	done
endef

rpm: check-installers
	$(call package,rpm)

deb: check-installers
	$(call package,deb)

# The htc-zygote packages for each of $(ZYGOTE_ARCHES), which a release signs
# and lists in its update before htc-fleetd is packaged.
zygote-packages:
	set -e; for arch in $(ZYGOTE_ARCHES); do \
		$(MAKE) rpm deb PKG_ARCH=$$arch PKG_NAMES=htc-zygote; \
	done

# htc-fleetd offers the packages of htc-zygote in $(ZYGOTE_DIR)/packages to
# machines, the Mac package of $(VERSION) if it is in $(PKG_DIR), and
# $(MAC_PACKAGE), $(WINDOWS_PACKAGE) and $(WINDOWS_SETUP). Run it after
# "make zygote-packages".
stage-packages: check-installers
	rm -rf $(ZYGOTE_DIR)/packages && mkdir -p $(ZYGOTE_DIR)/packages
	set -e; for arch in $(ZYGOTE_ARCHES); do \
		case $$arch in amd64) rpm=x86_64 ;; arm64) rpm=aarch64 ;; *) rpm=$$arch ;; esac; \
		for f in $(PKG_DIR)/htc-zygote_*_$$arch.deb $(PKG_DIR)/htc-zygote-*.$$rpm.rpm; do \
			test -f "$$f" || { echo "no $$f; run make zygote-packages"; exit 1; }; \
			cp "$$f" $(ZYGOTE_DIR)/packages/; \
		done; \
	done
	if [ -f $(PKG_DIR)/htc-mac-$(VERSION).pkg ]; then cp $(PKG_DIR)/htc-mac-$(VERSION).pkg $(ZYGOTE_DIR)/packages/; fi
	$(if $(strip $(INSTALLERS)),cp $(INSTALLERS) $(ZYGOTE_DIR)/packages/)

# The installer package for arm64 Macs, unsigned unless the settings that
# macmini/package/make-pkg names are set. HTCONDOR is a release directory of
# HTCondor built for arm64 macOS.
MAC_PKG ?= $(PKG_DIR)/htc-mac-$(VERSION).pkg

mac-pkg:
	@test -n "$(HTCONDOR)" || { echo "set HTCONDOR to an HTCondor release directory for arm64 macOS"; exit 1; }
	@mkdir -p $(dir $(MAC_PKG))
	$(HOSTGO) COMMIT=$(COMMIT) HTC_MAC_TAGS=$(HTC_MAC_TAGS) macmini/package/build "$(HTCONDOR)" "$(VERSION)" $(MAC_PKG)

# The Windows side: htc-wsl.exe and the htc-fleet WSL distribution's root file
# system. windows/msi/build.ps1, on Windows, makes the MSI from them.
WINDOWS_DIR := bin/windows

windows:
	@mkdir -p $(WINDOWS_DIR)/distro
	GOOS=windows GOARCH=amd64 $(GOBUILD) -o $(WINDOWS_DIR)/htc-wsl.exe ./windows/cmd/htc-wsl
	GOOS=linux GOARCH=amd64 $(GOBUILD) -o $(WINDOWS_DIR)/distro/htc-zygote ./cmd/htc-zygote
	GOOS=linux GOARCH=amd64 $(GOBUILD) -o $(WINDOWS_DIR)/distro/htc-wsl-link ./windows/cmd/htc-wsl-link
	$(HOSTGO) $(GO) run ./windows/cmd/htc-wsl wsl-conf > $(WINDOWS_DIR)/distro/wsl.conf
	cp windows/distro/10-wsl.conf windows/distro/20auto-upgrades windows/distro/htc-zygote.conf LICENSE $(WINDOWS_DIR)/distro/
	docker build --platform linux/amd64 -f windows/distro/Dockerfile \
		--output type=tar,dest=$(WINDOWS_DIR)/htc-fleet-wsl.tar $(WINDOWS_DIR)/distro
	gzip -9nf $(WINDOWS_DIR)/htc-fleet-wsl.tar

clean:
	rm -rf bin dist $(PKG_STAGE) $(WEB_DIST)
	rm -rf $(BUILDS)/*.gz $(BUILDS)/update.json $(BUILDS)/packages

# Common tasks. `make test` is what CI runs.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test deploy pin clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/hermes ./cmd/hermes

test:
	./tests/run-tests.sh

# make deploy                 every host in the manifest, canary first
# make deploy HOSTS="prometheus"   just those; DRY=1 builds and checks only; MANIFEST=... ships that manifest file and LOCAL=1 this
#                                  working tree instead of origin/main (docs/deploy.md);
#                                  SIGN_KEY=~/.ssh/<key> signs the manifest (default $HERMES_SIGN_KEY, else a pinned key it finds)
deploy:
	deploy/deploy.sh $(if $(MANIFEST),-m $(MANIFEST)) $(if $(LOCAL),-w) $(if $(SIGN_KEY),-k $(SIGN_KEY)) $(if $(DRY),-n) $(HOSTS)

# make pin OWNER_KEYS="a.pub b.pub"   pin the owner keys on every host (after a signed deploy); DRY=1, HOSTS=..., MANIFEST=... as for deploy
pin:
	deploy/pin-owner-keys.sh $(if $(MANIFEST),-m $(MANIFEST)) $(foreach k,$(OWNER_KEYS),-k $(k)) $(if $(DRY),-n) $(HOSTS)

clean:
	rm -rf bin

# Common tasks. `make test` is what CI runs.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test deploy pin vendor-yk-key clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/hermes ./cmd/hermes

test:
	./tests/run-tests.sh

# make deploy                 every host in the manifest, in deploy_order, canary first
# make deploy HOSTS="prometheus"   just those; DRY=1 builds and checks only; MANIFEST=... ships that manifest file and LOCAL=1 this
#                                  working tree instead of origin/main (docs/deploy.md);
#                                  SIGN_KEY=~/.ssh/<key> signs the manifest (default $HERMES_SIGN_KEY, else a pinned key it finds);
#                                  MANIFEST_ONLY=1 ships only the manifest to the Hermes each host runs: no build, no new release;
#                                  CANARY=heracles takes that host as the canary for this deploy (the rest keep their order);
#                                  AS_OWNER=1 logs in with the owner's keys, one touch per host (an agent session does so anyway)
#                                  APPROVE=1 asks for approval with a passkey, from a phone (docs/passkey-deploys.md);
#                                  NOTIFY="email app" with it asks, and says how it ended, on those channels of the manifest (all: every one)
deploy:
	deploy/deploy.sh $(if $(MANIFEST_ONLY),-M) $(if $(MANIFEST),-m $(MANIFEST)) $(if $(LOCAL),-w) $(if $(APPROVE),-a) $(if $(NOTIFY),-N "$(NOTIFY)") $(if $(SIGN_KEY),-k $(SIGN_KEY)) $(if $(CANARY),-c $(CANARY)) $(if $(AS_OWNER),-o) $(if $(DRY),-n) $(HOSTS)

# make pin OWNER_KEYS="a.pub b.pub"   pin the owner keys on every host (after a signed deploy); DRY=1, HOSTS=..., MANIFEST=..., AS_OWNER=1 as for deploy
pin:
	deploy/pin-owner-keys.sh $(if $(MANIFEST),-m $(MANIFEST)) $(foreach k,$(OWNER_KEYS),-k $(k)) $(if $(AS_OWNER),-o) $(if $(DRY),-n) $(HOSTS)

# make vendor-yk-key YK_KEY_TAG=v1.0.0   pin third_party/yk-key/yk-key (deploy.sh's YubiKey lookup) to that yk-key release
vendor-yk-key:
	scripts/vendor-yk-key.sh $(YK_KEY_TAG)

clean:
	rm -rf bin

# Common tasks. `make test` is what CI runs.
# The commit's ID, never a tag's name: this goes into a shell command as it is.
VERSION ?= $(shell git describe --always --dirty --exclude='*' 2>/dev/null || echo dev)
CHANGELOG = $(shell deploy/changelog.sh | base64 -w0)

.PHONY: build test deploy pin vendor-yk-key clean
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION) -X main.changelog=$(CHANGELOG)" -o bin/hermes ./cmd/hermes

test:
	./tests/run-tests.sh

# make deploy                 every host in the manifest, in deploy_order, canary first. It asks for approval with a passkey, from a phone
#                                  (docs/passkey-deploys.md): no hardware token and no SSH at the workstation
# make deploy HOSTS="prometheus"   just those; DRY=1 builds and checks only; MANIFEST=... ships that manifest file and LOCAL=1 this
#                                  working tree instead of origin/main (docs/deploy.md);
#                                  MANIFEST_ONLY=1 ships only the manifest to the Hermes each host runs: no build, no new release;
#                                  CANARY=heracles takes that host as the canary for this deploy (the rest keep their order);
#                                  NOTIFY="email app" asks, and says how it ended, on those channels of the manifest (all: every one)
# make deploy TOKEN=1         signed with the hardware token at the workstation instead, over SSH: for new pinned keys, a Home Assistant OS host, or
#                                  when the approval page is down (docs/deploy.md);
#                                  SIGN_KEY=~/.ssh/<key> signs with that key (default $HERMES_SIGN_KEY, else a pinned key it finds);
#                                  AS_OWNER=1 logs in with the owner's keys, one touch per host (an agent session does so anyway).
#                                  Either of those two means TOKEN=1. APPROVE=1 is the default spelled out.
# (a TOKEN in the environment is something else's, so only one on make's command line counts)
TOKEN_DEPLOY = $(if $(filter command,$(firstword $(origin TOKEN))),$(TOKEN))$(SIGN_KEY)$(AS_OWNER)
deploy:
	$(if $(and $(APPROVE),$(TOKEN_DEPLOY)),$(error APPROVE=1 asks for a passkey, and TOKEN=1, SIGN_KEY= and AS_OWNER=1 are for the hardware token: choose one))
	deploy/deploy.sh $(if $(MANIFEST_ONLY),-M) $(if $(MANIFEST),-m $(MANIFEST)) $(if $(LOCAL),-w) $(if $(TOKEN_DEPLOY),,-a) $(if $(NOTIFY),-N "$(NOTIFY)") $(if $(SIGN_KEY),-k $(SIGN_KEY)) $(if $(CANARY),-c $(CANARY)) $(if $(AS_OWNER),-o) $(if $(DRY),-n) $(HOSTS)

# make pin OWNER_KEYS="a.pub b.pub"   pin the owner keys on every host (after a signed deploy); DRY=1, HOSTS=..., MANIFEST=..., AS_OWNER=1 as for deploy
pin:
	deploy/pin-owner-keys.sh $(if $(MANIFEST),-m $(MANIFEST)) $(foreach k,$(OWNER_KEYS),-k $(k)) $(if $(AS_OWNER),-o) $(if $(DRY),-n) $(HOSTS)

# make vendor-yk-key YK_KEY_TAG=v1.0.0   pin third_party/yk-key/yk-key (deploy.sh's YubiKey lookup) to that yk-key release
vendor-yk-key:
	scripts/vendor-yk-key.sh $(YK_KEY_TAG)

clean:
	rm -rf bin

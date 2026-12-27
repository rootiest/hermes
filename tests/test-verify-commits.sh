#!/usr/bin/env bash
# Tests deploy/verify-commits.sh with throwaway repositories and keys.
set -u
cd "$(CDPATH='' cd -- "$(dirname "$0")/.." && pwd)" || exit 1
command -v gpg >/dev/null || { echo "verify-commits: skipped, no gpg"; exit 0; }
pass=0; fail=0
T=$(mktemp -d); trap 'gpgconf --homedir "$T/gpg" --kill all 2>/dev/null; rm -rf "$T"' EXIT
export GNUPGHOME=$T/gpg GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 HERMES_COMMIT_SIGNERS=$T/signers.asc
export GIT_AUTHOR_NAME=T GIT_AUTHOR_EMAIL=t@example.invalid GIT_COMMITTER_NAME=T GIT_COMMITTER_EMAIL=t@example.invalid
mkdir -m 700 "$GNUPGHOME" "$T/tmp"
for k in owner gitea; do gpg --batch -q --passphrase '' --quick-gen-key "$k@example.invalid" ed25519 sign never 2>/dev/null; done
gpg --armor --export owner@example.invalid > "$T/signers.asc"
# shellcheck disable=SC2034 # read by verify_commits
tmp=$T/tmp
. deploy/verify-commits.sh
R=$T/repo; git init -q -b main "$R"; git -C "$R" config gpg.format openpgp
G() { git -C "$R" "$@"; }
commit() { # commit <key or -> <file> <text>
  mkdir -p "$R/$(dirname "$2")"; echo "$3" >> "$R/$2"; G add -A
  if [ "$1" = - ]; then G commit -q --no-gpg-sign -m "$3"; else G commit -q -S"$1@example.invalid" -m "$3"; fi
}
main() { G update-ref refs/remotes/origin/main "$(G rev-parse HEAD)"; }
check() { # check <what> <want status> [text]
  local out st=0
  main; out=$(verify_commits "$R" wkd 2>&1) || st=1
  if [ "$st" = "$2" ] && grep -qF -- "${3:-}" <<<"$out"; then pass=$((pass + 1)); else fail=$((fail + 1)); echo "FAIL: $1: status $st: $out" >&2; fi
}
good() { G update-ref refs/hermes/verified "$(G rev-parse HEAD)"; }
commit - a one
check "the first check takes what is there" 0 "taken as good"
check "nothing new" 0
commit owner a two
check "signed by the owner" 0 "the 1 new commit(s)"
commit - wkd/x key
check "unsigned, only in a path that is not shipped" 0
commit - b evil; evil=$(G rev-parse --short=7 HEAD)
check "unsigned" 1 "$evil T, "
check "still stopped at the next deploy" 1 "nothing was deployed"
HERMES_SKIP_COMMIT_CHECK=1 check "skipped by hand" 0 "not checked"
good
commit gitea b "signed with Gitea's key"
check "another key is not enough" 1
good
mkdir -p "$R/wkd"; echo x > "$R/wkd/y"; commit - c "wkd and more"
check "a listed path does not cover the rest of the commit" 1
good
G checkout -q -b f; commit owner f feature; G checkout -q main; commit owner a three
G merge -q --no-ff -S"gitea@example.invalid" -m "merge f" f
check "a clean merge signed by Gitea" 0 "the 3 new commit(s)"
G checkout -q -b g; commit owner g feature; G checkout -q main
G merge -q --no-ff --no-commit g >/dev/null; echo evil > "$R/evil"; G add -A; G commit -q -S"gitea@example.invalid" -m "merge g"
check "a merge that adds something" 1 "merge g"
good
G checkout -q -b h; commit - h unsigned; G checkout -q main; G merge -q --no-ff --no-gpg-sign -m "merge h" h
check "an unsigned commit behind a clean merge" 1 ": unsigned"
G reset -q --hard HEAD~3
check "a rewritten main" 1 "was rewritten"
echo none > "$T/signers.asc"; good; commit owner a four
check "a key file without keys" 1 "no OpenPGP keys"
rm "$T/signers.asc"
check "no key file: not checked" 0
echo "verify-commits: $pass passed, $fail failed"
[ "$fail" = 0 ]

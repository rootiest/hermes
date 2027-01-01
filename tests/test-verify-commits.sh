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
# No window may open on the screen of whoever runs this, not for a passphrase, a card or trust in a certificate: each keyring that
# gpgsm is started with gets these settings too.
printf '%s\n' no-allow-mark-trusted disable-scdaemon 'pinentry-program /bin/false' > "$T/agent.conf"
cp "$T/agent.conf" "$GNUPGHOME/gpg-agent.conf"
if gpgsm=$(command -v gpgsm); then
  mkdir "$T/bin"
  cat > "$T/bin/gpgsm" <<EOF
#!/bin/sh
cp "$T/agent.conf" "\$GNUPGHOME/gpg-agent.conf"
gpgconf --reload gpg-agent
exec "$gpgsm" "\$@"
EOF
  chmod +x "$T/bin/gpgsm"; PATH=$T/bin:$PATH
fi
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
check() { # check <what> <want status> [text]; $out is what was said
  local st=0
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

# The rules one by one, each in a repository of its own: what makes a commit count, and what it is told when it does not.
gpg --armor --export owner@example.invalid > "$T/signers.asc"
fresh() { # fresh <name>: R is a new repository with one checked commit, which has wkd/
  R=$T/$1; git init -q -b main "$R"; G config gpg.format openpgp
  mkdir "$R/wkd"; echo key > "$R/wkd/key"; commit owner a base; good
}
by_hand() { # by_hand <key or -> <tree> <parent>...: a commit of any shape, which main is then put on
  local key=$1 tree=$2 p args=(); shift 2
  for p in "$@"; do args+=(-p "$p"); done
  [ "$key" = - ] || args+=(-S"$key@example.invalid")
  G reset -q --hard "$(G commit-tree "${args[@]}" -m "by hand" "$tree")"
}
with() { # with <file>: HEAD's tree and one file more
  { G ls-tree HEAD; printf '100644 blob %s\t%s\n' "$(echo more | G hash-object -w --stdin)" "$1"; } | G mktree
}
inject() { # inject <payload file> <signature file>: the commit of the payload, with the signature in it
  { sed '/^$/,$d' "$1"; printf 'gpgsig '; sed '2,$s/^/ /' "$2"; sed -n '/^$/,$p' "$1"; } >"$T/signed"
  G hash-object -t commit -w "$T/signed"
}
lose() { # lose <object>: as in a damaged repository
  local id; id=$(G rev-parse "$1"); rm -f "$R/.git/objects/${id:0:2}/${id:2}"
}
says() { # says <what> <want> <got>
  if [ "$2" = "$3" ]; then pass=$((pass + 1)); else fail=$((fail + 1)); echo "FAIL: $1: want $2, got $3" >&2; fi
}

fresh kinds
if command -v openssl >/dev/null; then
  x509() { # x509 <signer's certificate> <its key>: main is a commit with that X.509 signature
    commit - a "signed with a certificate"; G cat-file commit HEAD > "$T/payload"
    { echo "-----BEGIN SIGNED MESSAGE-----"
      openssl cms -sign -binary -in "$T/payload" -signer "$1" -inkey "$2" -md sha256 -outform DER | openssl base64
      echo "-----END SIGNED MESSAGE-----"; } > "$T/cms"
    G reset -q --hard "$(inject "$T/payload" "$T/cms")"
  }
  cert() { openssl req -newkey rsa:2048 -nodes -keyout "$T/$1.key" -subj "/CN=$1" -addext keyUsage=critical,digitalSignature,keyCertSign "${@:2}" 2>/dev/null; }
  cert self -x509 -days 30 -out "$T/self.pem"
  x509 "$T/self.pem" "$T/self.key"
  check "only OpenPGP counts: X.509" 1 "(not an OpenPGP signature)"
  good
  cert leaf -out "$T/leaf.csr"
  openssl x509 -req -in "$T/leaf.csr" -CA "$T/self.pem" -CAkey "$T/self.key" -CAcreateserial -days 30 -out "$T/leaf.pem" 2>/dev/null
  x509 "$T/leaf.pem" "$T/leaf.key"
  check "the same, issuer missing" 1 "(not an OpenPGP signature)"
  good
else
  echo "verify-commits: skipped, no openssl: only OpenPGP counts: X.509; the same, issuer missing"
fi
if command -v ssh-keygen >/dev/null; then
  ssh-keygen -q -t ed25519 -N '' -C t -f "$T/ssh"
  echo "t@example.invalid $(cat "$T/ssh.pub")" > "$T/allowed"; G config gpg.ssh.allowedSignersFile "$T/allowed"
  echo ssh >> "$R/a"; G add -A; G -c gpg.format=ssh commit -q -S"$T/ssh" -m "signed with SSH"
  check "only OpenPGP counts: SSH" 1 "(not an OpenPGP signature)"
else
  echo "verify-commits: skipped, no ssh-keygen: only OpenPGP counts: SSH"
fi

fresh parents; base=$(G rev-parse HEAD)
G checkout -q -b one; commit owner one one; G checkout -q -b two "$base"; commit owner two two; G checkout -q main
by_hand - "$(with more)" "$base" one two
check "three parents need a signature" 1 "by hand (not signed)"
by_hand owner "$(with more)" "$base" one two
check "three parents, signed" 0 "the 3 new commit(s)"
base=$(G rev-parse HEAD); tree=$(with root)
by_hand - "$tree"; root=$(G rev-parse HEAD); G reset -q --hard "$base"
by_hand owner "$tree" "$base" "$root"
check "a second root needs a signature" 1 "$(G rev-parse --short "$root") T, "

fresh tree; commit - a "its tree is gone"; lose "HEAD^{tree}"
check "an unreadable tree, one parent" 1 "its tree is gone (not signed)"
fresh tree-of-a-merge
G checkout -q -b f; commit owner f feature; G checkout -q main; commit owner a three
by_hand - "HEAD^{tree}" main f; lose "f^{tree}"
check "an unreadable tree, merge" 1 "by hand (a merge that is not what git makes of its parents, not signed)"
fresh gap; base=$(G rev-parse HEAD)
by_hand - "HEAD^{tree}" "$base"; gone=$(G rev-parse HEAD); G reset -q --hard "$base"
by_hand owner "HEAD^{tree}" "$base" "$gone"; main; lose "$gone"
check "an unreadable commit" 1 "could not"

# Keys: a primary key that can only certify, with a subkey that signs; a second key; one that has expired; one that is revoked later.
key() { gpg --batch -q --passphrase '' "$@" 2>/dev/null; }
fpr() { gpg --batch --list-keys --with-colons "$1@example.invalid" 2>/dev/null | awk -F: '$1 == "fpr" { print $10; exit }'; }
key --quick-gen-key subkey@example.invalid ed25519 cert never; key --quick-add-key "$(fpr subkey)" ed25519 sign never
for k in second revoked; do key --quick-gen-key "$k@example.invalid" ed25519 sign never; done
key --faked-system-time 20200101T000000 --quick-gen-key expired@example.invalid ed25519 sign 30d
listed() { gpg --armor --export "${@/%/@example.invalid}" > "$T/signers.asc"; }
fresh keys; listed owner subkey; commit subkey a one
check "a subkey of a listed key" 0 "the 1 new commit(s)"
listed owner second; commit second a two
check "the second listed key" 0 "the 1 new commit(s)"
printf '#!/bin/sh\nexec gpg --faked-system-time 20200102T000000 "$@"\n' > "$T/gpg-2020"; chmod +x "$T/gpg-2020"
listed owner expired; G config gpg.program "$T/gpg-2020"; commit expired a three; G config --unset gpg.program
check "a listed key that has expired" 1 ", which is listed but has expired)"
good; commit revoked a four
sed 's/^:---/---/' "$GNUPGHOME/openpgp-revocs.d/$(fpr revoked).rev" | gpg --batch -q --import 2>/dev/null
listed owner revoked
check "one that is revoked" 1 ", which is listed but revoked)"

listed owner; fresh website
commit gitea a "a squash"
check "a squash signed by Gitea" 1 ", which is not listed)"
bash -c "$(sed -n 's/^  git /git /p' <<<"$out")" # the command it printed
check "and accepted by hand" 0
G checkout -q -b f; echo f > "$R/a"; G commit -q -a -S"owner@example.invalid" -m f
G checkout -q main; echo m > "$R/a"; G commit -q -a -S"owner@example.invalid" -m m
G merge -q f >/dev/null 2>&1; echo solved > "$R/a"; G add -A; G commit -q -S"gitea@example.invalid" -m "merge f"
check "a conflict solved by Gitea" 1 "merge f (a merge that is not what git makes of its parents, signed with "
G commit -q --amend -S"owner@example.invalid" -m "merge f"
check "a conflict solved in a signed commit" 0 "the 3 new commit(s)"

full=$R; R=$T/shallow; git clone -q --depth 1 "file://$full" "$R"
check "a shallow clone" 1 "only a part"

fresh rewritten; commit owner a one; good; G reset -q --hard HEAD~1; commit owner a two; commit owner a three
check "a rewritten main, checked from the common commit" 1 "was rewritten"
bash -c "$(sed -n 's/^deploy: if you rewrote it,.*: git /git /p' <<<"$out")"
check "a rewritten main, checked from the common commit" 0 "the 2 new commit(s)"

fresh names; commit owner a one; G tag origin/main HEAD~1
check "the branch's full name is read" 0 "the 1 new commit(s)"
verify_commits "$R" wkd >/dev/null 2>&1
says "the branch's full name is read" "$(G rev-parse HEAD)" "${verified:-}"

fresh settings; commit owner a one
G config gpg.format ssh; G config gpg.minTrustLevel fully; G config diff.external true
check "settings of the repository do not matter" 0 "the 1 new commit(s)"
commit - wkd/key two
check "settings of the repository do not matter" 0 "the 1 new commit(s)"
commit - a three
check "settings of the repository do not matter" 1 "three (not signed)"

fresh subject; commit - a "$(printf 'one\033[2K\033[1A\rtwo')"
check "plain text in the list of commits" 1 "one[2K[1Atwo (not signed)"
says "plain text in the list of commits" 0 "$(LC_ALL=C grep -c $'[\001-\010\013-\037\177]' <<<"$out")"

fresh twice; commit owner a one
mkdir "$T/other"; cat > "$T/other/git" <<EOF
#!/bin/sh
# Another check of the same repository is done just before this one moves the mark.
case " \$* " in *" update-ref refs/hermes/verified "*) "$(command -v git)" -C "\$2" update-ref refs/hermes/verified refs/remotes/origin/main ;; esac
exec "$(command -v git)" "\$@"
EOF
chmod +x "$T/other/git"
PATH=$T/other:$PATH check "two checks at once" 1 "at the same time"

rm "$T/signers.asc"
check "no key file: not checked" 0
echo "verify-commits: $pass passed, $fail failed"
[ "$fail" = 0 ]

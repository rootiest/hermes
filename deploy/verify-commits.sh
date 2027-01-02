# shellcheck shell=bash
# verify-commits.sh: sourced by deploy.sh. Before anything of origin/main is run or shipped, checks who made what is new in it, so that a Gitea that
# was broken into cannot have its commits deployed (docs/security.md, "Who made the commits").
#
# The keys that count are in $HERMES_COMMIT_SIGNERS (default ~/.config/hermes/commit-signers.asc, public OpenPGP keys): on this workstation, in no
# repository. Without that file nothing is checked. Gitea's own key is not among them: it signs its merges, and whoever holds Gitea holds it.
# shellcheck disable=SC2034 # $verified is for the caller

# signed_by DIR COMMIT HOME KEYS: COMMIT has one good OpenPGP signature, made by one of KEYS (primary fingerprints) or a subkey of it. Only OpenPGP
# counts, and gpg's own status lines decide. Returns 1 and sets $why when it has not.
signed_by() {
  local st
  st=$(GNUPGHOME=$3 git -C "$1" -c gpg.program=gpg -c gpg.x509.program=false -c gpg.ssh.program=false -c gpg.minTrustLevel=undefined \
    verify-commit --raw "$2" 2>&1) && grep -q '^\[GNUPG:\] GOODSIG ' <<<"$st" &&
    awk -v keys="$4" 'BEGIN { split(keys, k); for (i in k) ok[k[i]] = 1 }
      $1 == "[GNUPG:]" && $2 == "VALIDSIG" { n++; if (!($NF in ok)) bad = 1 } END { exit !(n == 1 && !bad) }' <<<"$st" && return 0
  why=$(awk '$1 != "[GNUPG:]" { next }
    $2 == "EXPKEYSIG" { w = "signed with " $3 ", which is listed but has expired"; exit }
    $2 == "REVKEYSIG" { w = "signed with " $3 ", which is listed but revoked"; exit }
    $2 == "EXPSIG" { w = "its signature has expired"; exit }
    $2 == "BADSIG" { w = "its signature does not fit the commit"; exit }
    $2 == "ERRSIG" || $2 == "GOODSIG" { w = "signed with " $3 ", which is not listed"; exit }
    END { print w }' <<<"$st")
  [ -n "$why" ] || case $(git -C "$1" cat-file commit "$2" 2>/dev/null | sed -n '/^$/q;/^gpgsig/p') in
    "") why="not signed" ;;
    *"BEGIN PGP"*) why="its signature cannot be read" ;;
    *) why="not an OpenPGP signature" ;;
  esac
  return 1
}

# verify_commits DIR [PATH...]: every commit of DIR's origin/main since the last one checked (refs/hermes/verified, which it then moves) must be
#   - signed with one of the keys, or
#   - a merge of two parents whose tree is what git makes of them, which adds nothing to them, or
#   - one of one parent that touches only the PATHs, which are not shipped (rootiest-infra's wkd/, written by a bot).
# Any error of git's is a no. Sets $verified to the commit that was checked, which is the one to ship. Returns 1, and says which commits and why,
# when one is none of these.
verify_commits() {
  local dir keys=${HERMES_COMMIT_SIGNERS:-$HOME/.config/hermes/commit-signers.asc} ref=refs/hermes/verified home old new c why fprs t n rc=0 p=() bad=()
  dir=$(realpath -- "$1") || return 1 # the messages name it, for a command that works anywhere
  shift
  verified=""
  new=$(git -C "$dir" rev-parse --verify -q "refs/remotes/origin/main^{commit}") || { echo "deploy: $dir has no origin/main" >&2; return 1; }
  if [ ! -f "$keys" ]; then verified=$new; return 0; fi
  if [ "${HERMES_SKIP_COMMIT_CHECK:-}" = 1 ]; then
    echo "deploy: warning: HERMES_SKIP_COMMIT_CHECK=1: the commits of $dir are not checked" >&2
    verified=$new
    return 0
  fi
  if [ "$(git -C "$dir" rev-parse --is-shallow-repository)" != false ]; then
    echo "deploy: $dir has only a part of its history, so its commits cannot be checked. Get the rest (git -C $dir fetch --unshallow)" >&2
    return 1
  fi
  if ! old=$(git -C "$dir" rev-parse --verify -q "$ref^{commit}"); then
    git -C "$dir" update-ref "$ref" "$new" "" || return 1
    echo "deploy: note: first check of $dir's commits: what is on origin/main now (${new:0:7}) is taken as good"
    verified=$new
    return 0
  fi
  git -C "$dir" merge-base --is-ancestor "$old" "$new" || rc=$?
  if [ "$rc" = 1 ]; then
    c=$(git -C "$dir" merge-base "$old" "$new") || c=""
    echo "deploy: $dir's origin/main was rewritten: the last commit checked (${old:0:7}) is not in it. Nothing was deployed." >&2
    [ -z "$c" ] || echo "deploy: if you rewrote it, have everything after the last commit both have checked: git -C $dir update-ref $ref $c $old" >&2
    return 1
  elif [ "$rc" != 0 ]; then
    echo "deploy: git could not read the history of $dir (git -C $dir fsck); nothing was deployed" >&2
    return 1
  fi
  command -v gpg >/dev/null || { echo "deploy: gpg is not installed, so $dir's commits cannot be checked" >&2; return 1; }
  home=$(mktemp -d "${tmp:-${TMPDIR:-/tmp}}/signers.XXXXXX") || return 1
  if ! gpg --homedir "$home" --batch -q --import "$keys" 2>/dev/null; then
    echo "deploy: no OpenPGP keys in $keys; nothing was deployed" >&2
    rc=1
  elif ! git -C "$dir" rev-list --parents "$old..$new" >"$home/commits"; then
    echo "deploy: git could not list the new commits of $dir (git -C $dir fsck); nothing was deployed" >&2
    rc=1
  else
    fprs=$(gpg --homedir "$home" --batch --list-keys --with-colons 2>/dev/null | awk -F: '$1 == "pub" { p = 1 } $1 == "fpr" && p { print $10; p = 0 }')
    while read -r c t; do
      read -ra p <<<"$t"
      signed_by "$dir" "$c" "$home" "$fprs" && continue
      if [ ${#p[@]} = 2 ]; then
        t=$(git -C "$dir" merge-tree --write-tree "${p[@]}" 2>/dev/null) && [ "$t" = "$(git -C "$dir" rev-parse --verify -q "$c^{tree}")" ] && continue
        why="a merge that is not what git makes of its parents, $why"
      elif [ ${#p[@]} = 1 ] && [ $# -gt 0 ]; then
        git -C "$dir" diff-tree -r --quiet --ignore-submodules=none "${p[0]}" "$c" -- :/ "${@/#/:(top,exclude)}" 2>/dev/null && continue
      fi
      bad+=("$c $why")
    done <"$home/commits"
    n=$(wc -l <"$home/commits")
  fi
  gpgconf --homedir "$home" --kill all 2>/dev/null || true
  rm -rf "$home"
  [ "$rc" = 0 ] || return 1
  if [ ${#bad[@]} -gt 0 ]; then
    echo "deploy: nothing was deployed: ${#bad[@]} of the $n new commit(s) on $dir's origin/main do not count as the owner's (keys: $keys):" >&2
    for c in "${bad[@]:0:20}"; do
      echo "  $(git -C "$dir" log -1 --format='%h %an, %cs: %s' "${c%% *}" | LC_ALL=C tr -d '\000-\037\177') (${c#* })" >&2
    done
    [ ${#bad[@]} -le 20 ] || echo "  and $((${#bad[@]} - 20)) more" >&2
    c=${bad[0]%% *}
    echo "deploy: read each one first: git -C $dir show ${c:0:12}" >&2
    echo "deploy: squashing, rebasing or editing on Gitea's website makes commits that Gitea signs, and those do not count. One that nobody here made" \
      "means that somebody else can write to Gitea: then deploy nothing, not even with MANIFEST= or LOCAL=1, and change the tokens first" >&2
    echo "deploy: if the owner made them all, this accepts what is on origin/main now (${new:0:7}) and nothing later; then deploy again:" >&2
    echo "  git -C $dir update-ref $ref $new $old" >&2
    return 1
  fi
  if ! git -C "$dir" update-ref "$ref" "$new" "$old"; then
    echo "deploy: another deploy checked $dir's commits at the same time; run this one again" >&2
    return 1
  fi
  verified=$new
  [ "$n" = 0 ] || echo "deploy: checked who made the $n new commit(s) of $(basename "$dir")"
}

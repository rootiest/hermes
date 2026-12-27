# shellcheck shell=bash
# verify-commits.sh: sourced by deploy.sh. Before anything of origin/main is run or shipped, checks who made what is new in it, so that a Gitea that
# was broken into cannot have its commits deployed (docs/security.md, "Who made the commits").
#
# The keys that count are in $HERMES_COMMIT_SIGNERS (default ~/.config/hermes/commit-signers.asc, public OpenPGP keys): on this workstation, in no
# repository. Without that file nothing is checked. Gitea's own key is not among them: it signs its merges, and whoever holds Gitea holds it.

# verify_commits DIR [PATH...]: every commit of DIR's origin/main since the last one checked (refs/hermes/verified, which it then moves) must be
#   - signed with one of the keys, or
#   - a merge whose tree is what git makes of its parents, which adds nothing to them, or
#   - one that touches only the PATHs, which are not shipped (rootiest-infra's wkd/, written by a bot).
# Returns 1, and says which commits, when one is none of these.
verify_commits() {
  local dir=$1 keys=${HERMES_COMMIT_SIGNERS:-$HOME/.config/hermes/commit-signers.asc} ref=refs/hermes/verified home old new c parents bad=() n=0 rc=0
  shift
  [ -f "$keys" ] || return 0
  if [ "${HERMES_SKIP_COMMIT_CHECK:-}" = 1 ]; then
    echo "deploy: warning: HERMES_SKIP_COMMIT_CHECK=1: the commits of $dir are not checked" >&2
    return 0
  fi
  new=$(git -C "$dir" rev-parse --verify -q origin/main) || { echo "deploy: $dir has no origin/main" >&2; return 1; }
  if ! old=$(git -C "$dir" rev-parse --verify -q "$ref"); then
    git -C "$dir" update-ref "$ref" "$new"
    echo "deploy: note: first check of $dir's commits: what is on origin/main now (${new:0:7}) is taken as good"
    return 0
  fi
  if ! git -C "$dir" merge-base --is-ancestor "$old" "$new"; then
    echo "deploy: $dir's origin/main was rewritten: the last commit checked (${old:0:7}) is not in it. Nothing was deployed." >&2
    return 1
  fi
  # shellcheck disable=SC2154 # tmp: deploy.sh's, which removes it
  home=$(mktemp -d "$tmp/signers.XXXXXX")
  gpg --homedir "$home" --batch -q --import "$keys" 2>/dev/null || { echo "deploy: no OpenPGP keys in $keys; nothing was deployed" >&2; return 1; }
  while read -r c parents; do
    n=$((n + 1))
    case $(GNUPGHOME=$home git -C "$dir" -c gpg.program=gpg -c gpg.format=openpgp log -1 --format='%G?' "$c") in G | U) continue ;; esac
    # shellcheck disable=SC2086 # two parents, two words
    if [ "$(wc -w <<<"$parents")" = 2 ]; then
      [ "$(git -C "$dir" merge-tree --write-tree $parents 2>/dev/null)" = "$(git -C "$dir" rev-parse "$c^{tree}")" ] && continue
    elif [ -n "$parents" ] && [ $# -gt 0 ] && [ -z "$(git -C "$dir" diff --name-only "$parents" "$c" -- . "${@/#/:(exclude)}")" ]; then
      continue
    fi
    bad+=("$c")
  done < <(git -C "$dir" rev-list --parents "$old..$new")
  gpgconf --homedir "$home" --kill all 2>/dev/null || true
  if [ ${#bad[@]} -gt 0 ]; then
    echo "deploy: ${#bad[@]} new commit(s) on $dir's origin/main are not signed with a key of $keys:" >&2
    git -C "$dir" log --no-walk --format='  %h %an, %cs: %s' "${bad[@]}" >&2
    echo "deploy: nothing was deployed. Read them (git -C $dir show ${bad[0]:0:7}). If they are yours, deploy once with HERMES_SKIP_COMMIT_CHECK=1, then:" >&2
    echo "  git -C $dir update-ref $ref ${new:0:12}" >&2
    rc=1
  else
    git -C "$dir" update-ref "$ref" "$new" "$old"
    [ "$n" = 0 ] || echo "deploy: checked who made the $n new commit(s) of $(basename "$(realpath "$dir")")"
  fi
  return $rc
}

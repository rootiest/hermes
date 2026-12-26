#!/usr/bin/env bash
# changelog.sh: what changed, as the Markdown a Home Assistant OS host shows with an update (docs/haos.md). `make build` and deploy.sh put it inside
# the binary (main.changelog, in base64), so the signature on the binary covers it, and install-haos.sh takes it out there (hermes release changelog).
#
# One section for each of the last 30 merges, the newest first. Its heading is the version alone, as `hermes version` has it: Home Assistant finds the
# installed version's heading by that and shows only what is newer. Prints nothing outside a git checkout.
set -euo pipefail
unset CDPATH
cd -- "$(dirname -- "$0")/.." || exit 1
git log --first-parent -n 30 --date=short --format='%h|%ad|%s' 2>/dev/null |
  sed -E "s/^([^|]*\|[^|]*\|)Merge pull request '(.*)' (\(#[0-9]+\)) from .*$/\1\2 \3/; s/^([^|]*)\|([^|]*)\|(.*)$/## \1\n\n- \3, \2\n/" || true

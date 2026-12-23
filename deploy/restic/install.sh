#!/usr/bin/env bash
# install.sh [-o] <host>: run by the owner on the workstation. Sets up incremental restic backups of one host to Backblaze B2
# (docs/backup.md); <host> is a directory under hosts/ (hestia, atlas, heracles, prometheus). What it backs up is the manifest's
# (backup_job, backups), given to each run by Hermes (docs/rollout/backups-and-icon-deploys.md, M5e).
#   1. copies the scripts and the host's job.env to ~/<DIR> on the host
#   2. the first time, writes the host's .env (mode 0600): the B2 key for that host from
#      ~/.config/rootiest/b2-backup.env on this machine (<HOST>_B2_KEY_ID, <HOST>_B2_KEY, B2_BUCKET) and a repository
#      password made on the host itself, never printed or stored here
#   3. builds the restic-backup image; an .env still on restic's native B2 backend is moved to B2's S3 API (s3env.sh, hermes
#      #249), checked against the repository and put back if that fails; then initialises the repository
#      (s3:<endpoint>/<bucket>/<host>; with MIGRATE_FROM, copying the older repository's snapshots), and puts run.sh in the
#      crontab wrapped in hermes-job, replacing the job before B2
#   4. starts the first backup in the background (log: ~/<DIR>/backup.log)
# -o logs in with the owner's keys over connections of its own closed at the end (../owner-ssh.sh); an agent session does so without it.
# Re-running updates the scripts and keeps the secrets. Every file it replaces is copied to .bak/<file>.<timestamp> (compose standard C5).
# The repository password exists only in the host's .env: keep a copy in Vaultwarden, or the backups cannot be restored
# without the host.
set -euo pipefail
cd "$(dirname "$0")" > /dev/null
# shellcheck source=deploy/owner-ssh.sh
. ../owner-ssh.sh
trap owner_ssh_end EXIT
AS_OWNER=0
if [ "${1:-}" = -o ]; then AS_OWNER=1; shift; fi
host=${1:?usage: install.sh [-o] <host> (one of: $(ls hosts | tr '\n' ' '))}
[ -f "hosts/$host/job.env" ] || { echo "no hosts/$host/job.env" >&2; exit 1; }
MIGRATE_FROM=""
# shellcheck source=/dev/null
. "hosts/$host/job.env"
keys=$HOME/.config/rootiest/b2-backup.env
# B2's S3 endpoint for the bucket (the s3ApiUrl that b2_authorize_account returns); B2_S3_ENDPOINT in the key file overrides it.
# Read with sed, not sourced, so the keys stay out of this script's environment.
ep=$(sed -n 's/^B2_S3_ENDPOINT=//p' "$keys" 2>/dev/null | tail -1)
ep=${ep:-https://s3.us-east-005.backblazeb2.com}
# -o: the owner's keys from an agent session, over connections of this run's own; else none are shared
CTL=(-o ControlPath=none)
if owner_ssh_wanted "$AS_OWNER"; then owner_ssh_begin; CTL=("${OWNER_SSH_OPTS[@]}"); fi
# Agent sessions (ROOTIEST_AGENT=1) route to the agent key in ~/.ssh/config; otherwise the plain key (no YubiKey touch).
ID=(-i "$HOME/.ssh/id_ed25519" -o IdentitiesOnly=yes); [ -z "${ROOTIEST_AGENT:-}" ] || ID=()
# As the account Hermes runs as, whatever ~/.ssh/config picks (an agent session logs in as `agents`): deploy.sh, $HERMES_DEPLOY_USER.
K=("${ID[@]}" "${CTL[@]}" -o BatchMode=yes -o "User=${HERMES_DEPLOY_USER:-rootiest}")
# the remote login shell is fish: everything goes through /bin/bash (a fish `bash` function there drops exit codes)
R() { ssh "${K[@]}" "$SSH_HOST" "/bin/bash -c '$1'"; }
ts=$(date +%Y%m%d%H%M)
# put <local file> <name in the job directory> [mode]
put() {
  R "f=\$HOME/$DIR/$2; if [ -e \$f ]; then mkdir -p \$HOME/$DIR/.bak; cp -p \$f \$HOME/$DIR/.bak/$2.$ts; fi; cat > \$f.new && chmod ${3:-755} \$f.new && mv -f \$f.new \$f" < "$1"
  echo "  ~/$DIR/$2"
}

echo "1/4 $SSH_HOST: files"
R "mkdir -p ~/$DIR/stage ~/$DIR/cache"
for f in Dockerfile backup.sh verify.sh dumps.sh run.sh s3env.sh; do
  m=755; [ "$f" = Dockerfile ] && m=644
  put "$f" "$f" "$m"
done
put "hosts/$host/job.env" job.env 600
# what to back up comes from the manifest since M5e (hermes backup job --files, at each run): the hand-written lists are set aside
R "cd ~/$DIR && for f in paths excludes services; do if [ -e \$f ]; then mkdir -p .bak; mv -f \$f .bak/\$f.$ts; echo \"  ~/$DIR/\$f set aside (.bak/\$f.$ts)\"; fi; done"

echo "2/4 $SSH_HOST: secrets"
if R "test -f ~/$DIR/.env"; then
  echo "  .env kept"
else
  [ "$(stat -c %a "$keys")" = 600 ] || { echo "$keys must be mode 600" >&2; exit 1; }
  # read in a subshell so the keys never reach this script's environment
  (
    set -a
    # shellcheck source=/dev/null
    . "$keys"
    set +a
    up=${SOURCE^^}
    id_var=${up}_B2_KEY_ID key_var=${up}_B2_KEY
    : "${B2_BUCKET:?}" "${!id_var:?missing in $keys}" "${!key_var:?missing in $keys}"
    # B2's S3-compatible API, not restic's native b2: backend, whose B2 library stalls with no error (hermes #249)
    printf 'RESTIC_REPOSITORY=s3:%s/%s/%s\nAWS_ACCESS_KEY_ID=%s\nAWS_SECRET_ACCESS_KEY=%s\n' "$ep" "$B2_BUCKET" "$SOURCE" "${!id_var}" "${!key_var}"
  ) | R "umask 077 && { cat; printf \"RESTIC_PASSWORD=%s\n\" \$(openssl rand -hex 32); } > ~/$DIR/.env.new && mv ~/$DIR/.env.new ~/$DIR/.env"
  echo "  .env written (B2 key for $SOURCE, new repository password); store RESTIC_PASSWORD in Vaultwarden"
fi

echo "3/4 $SSH_HOST: image, repository, crontab"
{ echo "set -euo pipefail; cd ~/$DIR; ts=$ts; old=\$HOME/${MIGRATE_FROM:-/nonexistent}; ep=$ep"
  cat <<'EOS'
docker build -q -t restic-backup . > /dev/null && echo "  image restic-backup built"
# restic's native b2: backend stalls with no error until a step's time limit kills it (hermes #249): move the .env to B2's S3 API.
# The old .env goes to .bak first; if the repository cannot be read the new way, it is put back and the install stops.
if grep -q '^RESTIC_REPOSITORY=b2:' .env; then
  mkdir -p .bak
  cp -p .env ".bak/.env.$ts"
  if ! (umask 077 && ./s3env.sh "$ep" < .env > .env.new); then
    rm -f .env.new
    echo "  .env could not be moved to B2's S3 API (s3env.sh above): left as it was" >&2
    exit 1
  fi
  mv -f .env.new .env
  if ./run.sh cat config > /dev/null 2>&1; then
    echo "  .env moved to B2's S3 API ($ep); the old one is .bak/.env.$ts"
  else
    cp -p ".bak/.env.$ts" .env
    echo "  the repository cannot be read over B2's S3 API ($ep): .env put back as it was" >&2
    exit 1
  fi
fi
if ./run.sh cat config > /dev/null 2>&1; then
  echo "  repository already initialised"
elif [ -f "$old" ]; then
  # same chunker parameters as the old repository, so its data deduplicates; then copy its snapshots across
  umask 077
  sed -n 's/^RESTIC_REPOSITORY=/RESTIC_FROM_REPOSITORY=/p; s/^RESTIC_PASSWORD=/RESTIC_FROM_PASSWORD=/p' "$old" > stage/from.env
  r() { docker run --rm --name job-restic-init-$$-$RANDOM --network host --env-file .env --env-file stage/from.env -v "$PWD/cache:/root/.cache/restic" \
    --memory 768m --entrypoint restic restic-backup "$@"; }
  r init --copy-chunker-params
  r copy
  rm -f stage/from.env
else
  ./run.sh init
fi
mkdir -p .bak
crontab -l > ".bak/crontab.$ts" 2>/dev/null || : > ".bak/crontab.$ts"
. ./job.env
# wrapped, so Hermes sees a run fail or stop running, and can hold it during a failback (hermes docs/rollout/backups-and-icon-deploys.md, M5c)
line="$CRON \$HOME/.local/share/hermes/hermes-job restic -- $PWD/run.sh >> $PWD/backup.log 2>&1"
# the weekly restore check (VERIFY_CRON), wrapped so Hermes sees it fail or stop running (hermes docs/rollout/backups-and-icon-deploys.md, M5b)
vline=${VERIFY_CRON:+"$VERIFY_CRON \$HOME/.local/share/hermes/hermes-job restic-verify -- $PWD/run.sh verify >> $PWD/verify.log 2>&1"}
{ grep -vF -e "$PWD/run.sh" -e "/restic-ha/run.sh" ".bak/crontab.$ts" || true; echo "$line"; [ -z "$vline" ] || echo "$vline"; } | crontab -
crontab -l | grep -F run.sh
echo "4/4 first backup, in the background: tail -f $PWD/backup.log"
nohup ./run.sh >> backup.log 2>&1 < /dev/null &
EOS
} | ssh "${K[@]}" "$SSH_HOST" '/bin/bash -s'

# restic-backup: restic plus sqlite3 (consistent copies of live SQLite databases) and jq (the status page reports).
# Built on each backed-up host by install.sh; run.sh starts it.
FROM restic/restic:0.19.1
RUN apk add --no-cache sqlite jq
COPY backup.sh verify.sh /
ENTRYPOINT ["/backup.sh"]

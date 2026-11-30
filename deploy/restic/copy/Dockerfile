# restic-copy: restic-backup's tools plus rclone, for the copies of every host's repository in a second B2 account (copy.sh, hermes #224).
# The source is read through restic's rclone: backend so it can carry its own key: restic's s3: backend takes one AWS_* key pair, and the
# copy needs the other account's.
FROM restic/restic:0.19.1
RUN apk add --no-cache sqlite jq rclone
# the source remote is all in RCLONE_CONFIG_SRC_* (copy.sh): no config file, and no notice on every run that there is none
ENV RCLONE_CONFIG=/dev/null
COPY verify.sh /
ENTRYPOINT ["restic"]

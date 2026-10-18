#!/usr/bin/env python3
# mqtt-users.py: make one write-only Mosquitto user per Hermes host (docs/notify.md, "Credentials per host").
#
#   mqtt-users.py --out DIR --private FILE [--topic T] [--prefix hermes-] HOST...
#
# For each HOST it makes a random password, and writes to DIR what a broker needs and none of what an attacker wants: passwd.add (the users with PBKDF2
# hashes, in Mosquitto 2's own format) and acl.add (each user may only WRITE the alert topic: it cannot subscribe, and it cannot publish anywhere else).
# The passwords go to the PRIVATE file only (mode 0600, JSON {user: password}), to be distributed to the hosts and then deleted. Nothing secret is printed.
import argparse, base64, hashlib, json, os, secrets, sys

ITER = 101  # what Mosquitto 2's mosquitto_passwd uses


def hash_line(user: str, password: str) -> str:
    salt = os.urandom(12)
    h = hashlib.pbkdf2_hmac("sha512", password.encode(), salt, ITER, dklen=64)
    return "%s:$7$%d$%s$%s" % (user, ITER, base64.b64encode(salt).decode(), base64.b64encode(h).decode())


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--out", required=True)
    ap.add_argument("--private", required=True)
    ap.add_argument("--topic", default="rootiest/failover/alert")
    ap.add_argument("--prefix", default="hermes-")
    ap.add_argument("hosts", nargs="+")
    a = ap.parse_args()
    for h in a.hosts:
        if not h.replace("-", "").isalnum() or not h[0].isalpha() or h != h.lower():
            sys.exit("not a host name: %r" % h)
    if "+" in a.topic or "#" in a.topic or " " in a.topic:
        sys.exit("the topic must be a plain publish topic")
    os.umask(0o077)
    os.makedirs(a.out, exist_ok=True)
    passwords = {}
    passwd, acl = [], []
    for h in a.hosts:
        user = a.prefix + h
        pw = secrets.token_urlsafe(32)
        passwords[user] = pw
        passwd.append(hash_line(user, pw))
        acl.append("user %s\ntopic write %s\n" % (user, a.topic))
    with open(os.path.join(a.out, "passwd.add"), "w") as f:
        f.write("\n".join(passwd) + "\n")
    with open(os.path.join(a.out, "acl.add"), "w") as f:
        f.write("\n" + "\n".join(acl))
    fd = os.open(a.private, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as f:
        json.dump(passwords, f)
    for name in ("passwd.add", "acl.add"):
        os.chmod(os.path.join(a.out, name), 0o644)  # hashes and topic names: nothing in them is secret
    print("wrote %s and %s for %s; passwords (not shown) in %s mode 0600" % (os.path.join(a.out, "passwd.add"), os.path.join(a.out, "acl.add"), ", ".join(a.prefix + h for h in a.hosts), a.private))
    return 0


if __name__ == "__main__":
    sys.exit(main())

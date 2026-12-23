// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package trust

import (
	"bytes"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ReleaseNamespace is what an owner's SSH signature of a release is made for (`ssh-keygen -Y sign -n hermes-release`).
const ReleaseNamespace = "hermes-release"

// releaseHeader is the first line of a release statement.
const releaseHeader = "hermes-release-v1"

const (
	// ApprovalLifetime is how long an approval asked for has: from when the statement is made to when the last host must have received it.
	ApprovalLifetime = 10 * time.Minute
	// maxApprovalLifetime is the longest a host accepts, whatever a statement says.
	maxApprovalLifetime = 15 * time.Minute
)

var (
	releaseIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)
	versionRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,79}$`)
	hostRE      = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	platformRE  = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)
	sha512RE    = regexp.MustCompile(`^[0-9a-f]{128}$`)
)

// ErrExpired is an approval that came too late.
var ErrExpired = errors.New("the release's approval has expired")

// Release is what is signed: one whole release. The binary holds the scripts and the unit that install it (deploy/embed.go), so its hash covers them.
type Release struct {
	ID       string
	Version  string            // the Hermes version; for a manifest-only release, manifest-<the start of its SHA-256>
	Manifest string            // the manifest's SHA-512
	Binaries map[string]string // the binary's SHA-512 for each platform (linux/amd64); none in a manifest-only release
	Hosts    []string          // the hosts it may be installed on, in order; one to approve names them, one signed at the workstation does not
	Made     time.Time
	Expires  time.Time // when the approval must have reached the hosts; zero for one signed at the workstation, which has no such limit
}

// NewRelease is a release of manifest and binaries (platform: SHA-512) made now. A lifetime of 0 makes one that does not expire.
func NewRelease(version string, manifest []byte, binaries map[string]string, now time.Time, lifetime time.Duration) Release {
	id := make([]byte, 16)
	rand.Read(id)
	r := Release{ID: hex.EncodeToString(id), Version: version, Manifest: SHA512(manifest), Binaries: binaries, Made: now.UTC().Truncate(time.Second)}
	if lifetime > 0 {
		r.Expires = r.Made.Add(lifetime)
	}
	return r
}

// ManifestOnly says whether the release is only a manifest, for the Hermes each host already runs.
func (r Release) ManifestOnly() bool { return len(r.Binaries) == 0 }

// Bytes is the statement as it is signed: one line per fact, in one order.
func (r Release) Bytes() []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\nid %s\nversion %s\nmanifest sha512 %s\n", releaseHeader, r.ID, r.Version, r.Manifest)
	platforms := make([]string, 0, len(r.Binaries))
	for p := range r.Binaries {
		platforms = append(platforms, p)
	}
	slices.Sort(platforms)
	for _, p := range platforms {
		fmt.Fprintf(&b, "binary %s sha512 %s\n", p, r.Binaries[p])
	}
	if len(r.Hosts) > 0 {
		fmt.Fprintf(&b, "hosts %s\n", strings.Join(r.Hosts, " "))
	}
	fmt.Fprintf(&b, "made %s\n", r.Made.UTC().Format(time.RFC3339))
	if !r.Expires.IsZero() {
		fmt.Fprintf(&b, "expires %s\n", r.Expires.UTC().Format(time.RFC3339))
	}
	return []byte(b.String())
}

// ParseRelease reads a statement, which must be in the one form Bytes writes.
func ParseRelease(b []byte) (Release, error) {
	bad := func(what string) (Release, error) {
		return Release{}, fmt.Errorf("the release statement's %s line is malformed", what)
	}
	lines := strings.Split(string(b), "\n")
	if lines[0] != releaseHeader {
		return Release{}, errors.New("not a Hermes release statement")
	}
	r := Release{Binaries: map[string]string{}}
	for _, l := range lines[1:] {
		f := strings.Split(l, " ")
		switch {
		case f[0] == "id" && len(f) == 2:
			r.ID = f[1]
		case f[0] == "version" && len(f) == 2:
			r.Version = f[1]
		case f[0] == "manifest" && len(f) == 3:
			r.Manifest = f[2]
		case f[0] == "binary" && len(f) == 4:
			if !platformRE.MatchString(f[1]) || !sha512RE.MatchString(f[3]) {
				return bad("binary")
			}
			r.Binaries[f[1]] = f[3]
		case f[0] == "hosts" && len(f) >= 2:
			r.Hosts = f[1:]
			for i, h := range r.Hosts {
				if !hostRE.MatchString(h) || slices.Contains(r.Hosts[:i], h) {
					return bad("hosts")
				}
			}
		case (f[0] == "made" || f[0] == "expires") && len(f) == 2:
			t, err := time.Parse(time.RFC3339, f[1])
			if err != nil {
				return bad(f[0])
			}
			if f[0] == "made" {
				r.Made = t.UTC()
			} else {
				r.Expires = t.UTC()
			}
		}
	}
	switch {
	case !releaseIDRE.MatchString(r.ID):
		return bad("id")
	case !versionRE.MatchString(r.Version):
		return bad("version")
	case !sha512RE.MatchString(r.Manifest):
		return bad("manifest")
	case r.Made.IsZero():
		return bad("made")
	}
	if !bytes.Equal(r.Bytes(), b) { // an unknown, repeated or missing line, another order or another way to write a time
		return Release{}, errors.New("the release statement is not in its one form")
	}
	return r, nil
}

// Challenge is what a passkey signs to approve a statement: its SHA-512.
func Challenge(statement []byte) []byte {
	h := sha512.Sum512(statement)
	return h[:]
}

// ShortDigest is the start of a statement's SHA-512 in groups, for a person to compare: the deploy and the approval page both show it.
func ShortDigest(statement []byte) string {
	h := hex.EncodeToString(Challenge(statement)[:8])
	return h[:4] + " " + h[4:8] + " " + h[8:12] + " " + h[12:]
}

// SHA512 is the hex SHA-512 of b.
func SHA512(b []byte) string {
	h := sha512.Sum512(b)
	return hex.EncodeToString(h[:])
}

// FileSHA512 is the hex SHA-512 of a file.
func FileSHA512(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha512.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SignedRelease is a release and its signatures, which a host keeps as its manifest's .sig: the release key's, and an owner's, made with an SSH key or a
// passkey.
type SignedRelease struct {
	Statement  []byte
	Release    Release
	ReleaseSig []byte    // ML-DSA-87, by the workstation's release key
	SSH        []byte    // an armored SSH signature, or
	Approval   *Approval // a passkey's
}

const (
	releaseSigBlock = "HERMES RELEASE SIGNATURE"
	approvalBlock   = "HERMES PASSKEY APPROVAL"
	sshSigBlock     = "SSH SIGNATURE"
)

func writeBlock(b *bytes.Buffer, name string, content []byte) {
	fmt.Fprintf(b, "-----BEGIN %s-----\n", name)
	s := base64.StdEncoding.EncodeToString(content)
	for len(s) > 70 {
		b.WriteString(s[:70] + "\n")
		s = s[70:]
	}
	fmt.Fprintf(b, "%s\n-----END %s-----\n", s, name)
}

// Encode is the .sig file.
func (s SignedRelease) Encode() ([]byte, error) {
	var b bytes.Buffer
	b.Write(s.Statement)
	if len(s.ReleaseSig) > 0 {
		writeBlock(&b, releaseSigBlock, s.ReleaseSig)
	}
	switch {
	case s.Approval != nil && len(s.SSH) == 0:
		j, err := json.Marshal(s.Approval)
		if err != nil {
			return nil, err
		}
		writeBlock(&b, approvalBlock, j)
	case s.Approval == nil && len(s.SSH) > 0:
		b.Write(bytes.TrimSpace(s.SSH))
		b.WriteByte('\n')
	default:
		return nil, errors.New("a signed release has one owner's signature")
	}
	return b.Bytes(), nil
}

// isRelease says whether a .sig file is a signed release, not a manifest's own signature.
func isRelease(sig []byte) bool { return bytes.HasPrefix(sig, []byte(releaseHeader+"\n")) }

// ParseSignedRelease reads a .sig file: the statement, then each signature at most once and nothing else.
func ParseSignedRelease(b []byte) (SignedRelease, error) {
	i := bytes.Index(b, []byte("-----BEGIN "))
	if i < 0 {
		return SignedRelease{}, ErrMalformed
	}
	s := SignedRelease{Statement: bytes.Clone(b[:i])}
	var err error
	if s.Release, err = ParseRelease(s.Statement); err != nil {
		return SignedRelease{}, err
	}
	rest := string(b[i:])
	for strings.TrimSpace(rest) != "" {
		head, body, ok := strings.Cut(strings.TrimLeft(rest, "\n"), "-----\n")
		name, isBegin := strings.CutPrefix(head, "-----BEGIN ")
		if !ok || !isBegin {
			return SignedRelease{}, ErrMalformed
		}
		content, after, ok := strings.Cut(body, "-----END "+name+"-----")
		if !ok {
			return SignedRelease{}, ErrMalformed
		}
		rest = after
		if name == sshSigBlock {
			if s.SSH != nil || s.Approval != nil {
				return SignedRelease{}, ErrMalformed
			}
			s.SSH = []byte(armorBegin + "\n" + content + armorEnd)
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(content), ""))
		if err != nil {
			return SignedRelease{}, ErrMalformed
		}
		switch {
		case name == releaseSigBlock && s.ReleaseSig == nil && len(raw) > 0:
			s.ReleaseSig = raw
		case name == approvalBlock && s.Approval == nil && s.SSH == nil:
			var a Approval
			if err := json.Unmarshal(raw, &a); err != nil {
				return SignedRelease{}, ErrMalformed
			}
			s.Approval = &a
		default:
			return SignedRelease{}, ErrMalformed
		}
	}
	if s.SSH == nil && s.Approval == nil {
		return SignedRelease{}, ErrMalformed
	}
	return s, nil
}

// Verify checks a release's signatures with a host's pinned keys: the release key's when one is pinned (always, for an approval), and the owner's. It
// does not check that an approval is still in time: that is for when it arrives (CheckTime), and a host goes on running the release after it.
func (s SignedRelease) Verify(keys OwnerKeys, now time.Time) (Signer, error) {
	if s.Release.Made.After(now.Add(MaxFuture)) {
		return nil, fmt.Errorf("the release is dated %s, in the future", s.Release.Made.Format(time.RFC3339))
	}
	if len(keys.Release) > 0 || s.Approval != nil {
		if _, err := verifyReleaseSig(s.Statement, s.ReleaseSig, keys.Release); err != nil {
			return nil, err
		}
	}
	if s.Approval == nil {
		by, err := Verify(s.SSH, s.Statement, ReleaseNamespace, keys.SSH)
		if err != nil {
			return nil, err
		}
		return by, nil
	}
	if err := s.Release.checkApprovable(); err != nil {
		return nil, err
	}
	by, err := VerifyApproval(Challenge(s.Statement), *s.Approval, keys.Passkeys)
	if err != nil {
		return nil, err
	}
	return by, nil
}

// checkApprovable refuses a statement for approval that names no hosts, never expires, or lives longer than a host allows.
func (r Release) checkApprovable() error {
	if len(r.Hosts) == 0 {
		return errors.New("a release to approve must name its hosts, and this one does not")
	}
	if r.Expires.IsZero() {
		return errors.New("a release to approve must expire, and this one does not")
	}
	if d := r.Expires.Sub(r.Made); d <= 0 || d > maxApprovalLifetime {
		return fmt.Errorf("a release to approve expires within %s of being made, not after %s", maxApprovalLifetime, d)
	}
	return nil
}

// maxClockLead is how far ahead of this host's clock a release to approve may be made.
const maxClockLead = 2 * time.Minute

// CheckTime checks that a release to approve is current: it expires, soon, and has not yet.
func (r Release) CheckTime(now time.Time) error {
	if err := r.checkApprovable(); err != nil {
		return err
	}
	if r.Made.After(now.Add(maxClockLead)) {
		return fmt.Errorf("the release is dated %s, in the future (check the clocks)", r.Made.Format(time.RFC3339))
	}
	if !now.Before(r.Expires) {
		return ErrExpired
	}
	return nil
}

// VerifyReleaseSig checks a statement's release key signature alone: what a host asks before it takes files for a release nobody has approved yet.
func VerifyReleaseSig(statement, sig []byte, keys OwnerKeys) error {
	_, err := verifyReleaseSig(statement, sig, keys.Release)
	return err
}

// CheckBinary checks that the file at path is the release's binary for platform.
func (r Release) CheckBinary(path, platform string) error {
	want, ok := r.Binaries[platform]
	if !ok {
		return fmt.Errorf("the signed release names no binary for %s", platform)
	}
	got, err := FileSHA512(path)
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("the binary is not the one the release was signed for (its sha512 differs)")
	}
	return nil
}

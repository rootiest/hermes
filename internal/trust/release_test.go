// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package trust_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	. "git.rootiest.dev/rootiest/hermes/internal/trust"
	"git.rootiest.dev/rootiest/hermes/internal/trust/trusttest"
)

const site = "hermes.example.org"

var (
	at       = time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	manifest = []byte("version: 1\nhosts: {}\n")
)

type relRig struct {
	t      *testing.T
	signer *ReleaseSigner
	pass   *trusttest.Passkey
	keys   OwnerKeys
	sshKey string
}

func newRelRig(t *testing.T) *relRig {
	t.Helper()
	dir := t.TempDir()
	s, err := GenerateReleaseKey(filepath.Join(dir, "release.key"), "ws")
	if err != nil {
		t.Fatal(err)
	}
	r := &relRig{t: t, signer: s, pass: trusttest.New(site), sshKey: filepath.Join(dir, "owner")}
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "owner@test", "-f", r.sshKey).CombinedOutput(); err != nil {
		t.Skipf("no ssh-keygen: %v %s", err, out)
	}
	line, _ := os.ReadFile(r.sshKey + ".pub")
	pub, err := ParseAuthorizedKey(string(line))
	if err != nil {
		t.Fatal(err)
	}
	r.keys = OwnerKeys{SSH: []PublicKey{pub}, Passkeys: []Passkey{r.pass.Public()}, Release: []ReleaseKey{s.Public()}}
	return r
}

func (r *relRig) release(lifetime time.Duration) Release {
	rel := NewRelease("abc1234", manifest, map[string]string{"linux/amd64": SHA512([]byte("amd")), "linux/arm64": SHA512([]byte("arm"))}, at, lifetime)
	if lifetime > 0 {
		rel.Hosts = []string{"a", "b"}
	}
	return rel
}

func (r *relRig) approved(rel Release) SignedRelease {
	r.t.Helper()
	st := rel.Bytes()
	sig, err := r.signer.Sign(st)
	if err != nil {
		r.t.Fatal(err)
	}
	a := r.pass.Approve(Challenge(st))
	return SignedRelease{Statement: st, Release: rel, ReleaseSig: sig, Approval: &a}
}

func (r *relRig) sshSign(st []byte, ns string) []byte {
	r.t.Helper()
	msg := filepath.Join(r.t.TempDir(), "st")
	os.WriteFile(msg, st, 0o600)
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-n", ns, "-f", r.sshKey, msg).CombinedOutput(); err != nil {
		r.t.Fatalf("%v %s", err, out)
	}
	b, _ := os.ReadFile(msg + ".sig")
	return b
}

func encode(t *testing.T, s SignedRelease) []byte {
	t.Helper()
	b, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAnApprovedReleaseVerifiesAsItsManifestsSignature(t *testing.T) {
	r := newRelRig(t)
	sig := encode(t, r.approved(r.release(ApprovalLifetime)))
	res, err := VerifyManifest(manifest, sig, r.keys, at.Add(time.Minute))
	if err != nil || res.Release == nil || !res.Signed.Equal(at) || res.By.Fingerprint() != r.pass.Public().Fingerprint() {
		t.Fatalf("%+v %v", res, err)
	}
	// the daemon goes on starting with it long after the approval's ten minutes
	if _, err := VerifyManifest(manifest, sig, r.keys, at.Add(400*24*time.Hour)); err != nil {
		t.Errorf("later: %v", err)
	}
	if _, err := VerifyManifest([]byte("version: 1\n"), sig, r.keys, at); err == nil || !strings.Contains(err.Error(), "another manifest") {
		t.Errorf("another manifest: %v", err)
	}
	if got, err := SignedAt(sig); err != nil || !got.Equal(at) {
		t.Errorf("%v %v", got, err)
	}
	if _, err := VerifyManifest(manifest, sig, r.keys, at.Add(-2*time.Hour)); err == nil {
		t.Error("made in the future")
	}
}

func TestBothSignaturesAreRequired(t *testing.T) {
	r := newRelRig(t)
	other := newRelRig(t)
	good := r.approved(r.release(ApprovalLifetime))

	none := good
	none.ReleaseSig = nil
	stranger := good
	stranger.ReleaseSig, _ = other.signer.Sign(good.Statement)
	strangerPass := good
	a := other.pass.Approve(Challenge(good.Statement))
	strangerPass.Approval = &a
	for name, c := range map[string]struct {
		s    SignedRelease
		want error
	}{
		"no release key signature":   {none, ErrNoReleaseSig},
		"another release key's":      {stranger, ErrNoReleaseSig},
		"a passkey that is not ours": {strangerPass, ErrUnknownPasskey},
	} {
		if _, err := c.s.Verify(r.keys, at); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	// an approval is refused on a host that pins no release key, whatever else it pins
	keys := r.keys
	keys.Release = nil
	if _, err := good.Verify(keys, at); !errors.Is(err, ErrNoReleaseSig) {
		t.Errorf("no release key pinned: %v", err)
	}
}

// Everything the passkey signs over must be right: the challenge, the origin, the relying party and the flags.
func TestWhatAnApprovalMustNotSurvive(t *testing.T) {
	r := newRelRig(t)
	st := r.release(ApprovalLifetime).Bytes()
	ch := Challenge(st)
	if by, err := VerifyApproval(ch, r.pass.Approve(ch), r.keys.Passkeys); err != nil || by.RPID != site {
		t.Fatalf("%v", err)
	}
	with := func(f func(p *trusttest.Passkey)) Approval {
		p := *r.pass
		f(&p)
		return p.Approve(ch)
	}
	for name, c := range map[string]struct {
		a    Approval
		want error
	}{
		"another release's challenge": {r.pass.Approve(Challenge(r.release(ApprovalLifetime).Bytes())), ErrWrongChallenge},
		"no challenge":                {r.pass.Approve(nil), ErrWrongChallenge},
		"another origin":              {with(func(p *trusttest.Passkey) { p.Origin = "https://evil.example.org" }), ErrWrongOrigin},
		"plain http":                  {with(func(p *trusttest.Passkey) { p.Origin = "http://" + site }), ErrWrongOrigin},
		"another port":                {with(func(p *trusttest.Passkey) { p.Origin = "https://" + site + ":8443" }), ErrWrongOrigin},
		"in another site's frame":     {with(func(p *trusttest.Passkey) { p.Extra = map[string]any{"crossOrigin": true} }), ErrWrongOrigin},
		"with a top origin":           {with(func(p *trusttest.Passkey) { p.Extra = map[string]any{"topOrigin": "https://x.example.org"} }), ErrWrongOrigin},
		"another relying party":       {with(func(p *trusttest.Passkey) { p.RPID = "example.org" }), ErrWrongSite},
		"not touched":                 {with(func(p *trusttest.Passkey) { p.Flags = 0x04 }), ErrNotTouched},
		"user not verified":           {with(func(p *trusttest.Passkey) { p.Flags = 0x01 }), ErrNotVerified},
		"making a passkey":            {with(func(p *trusttest.Passkey) { p.Type = "webauthn.create" }), nil},
	} {
		if _, err := VerifyApproval(ch, c.a, r.keys.Passkeys); err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	// a courier that changes what was signed
	for name, f := range map[string]func(a *Approval){
		"flags set after signing": func(a *Approval) { a.AuthenticatorData[32] |= 0x80 },
		"client data changed":     func(a *Approval) { a.ClientData = append(a.ClientData, ' ') },
		"a changed signature":     func(a *Approval) { a.Signature[100] ^= 1 },
		"an empty signature":      func(a *Approval) { a.Signature = nil },
		"nothing at all":          func(a *Approval) { *a = Approval{} },
	} {
		a := r.pass.Approve(ch)
		f(&a)
		if _, err := VerifyApproval(ch, a, r.keys.Passkeys); !errors.Is(err, ErrUnknownPasskey) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnApprovalIsForAShortTime(t *testing.T) {
	r := newRelRig(t)
	rel := r.release(ApprovalLifetime)
	if err := rel.CheckTime(at.Add(ApprovalLifetime - time.Second)); err != nil {
		t.Errorf("in time: %v", err)
	}
	for _, late := range []time.Duration{ApprovalLifetime, time.Hour} {
		if err := rel.CheckTime(at.Add(late)); !errors.Is(err, ErrExpired) {
			t.Errorf("after %s: %v", late, err)
		}
	}
	if err := rel.CheckTime(at.Add(-time.Hour)); err == nil {
		t.Error("made in the future")
	}
	for name, life := range map[string]time.Duration{"never expires": 0, "expires in a day": 24 * time.Hour} {
		long := r.release(life)
		if err := long.CheckTime(at); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := r.approved(long).Verify(r.keys, at); err == nil {
			t.Errorf("%s: its approval verifies", name)
		}
	}
}

func TestAReleaseSignedAtTheWorkstation(t *testing.T) {
	r := newRelRig(t)
	rel := r.release(0)
	st := rel.Bytes()
	rs, _ := r.signer.Sign(st)
	s := SignedRelease{Statement: st, Release: rel, ReleaseSig: rs, SSH: r.sshSign(st, ReleaseNamespace)}
	res, err := VerifyManifest(manifest, encode(t, s), r.keys, at)
	if err != nil || !strings.HasSuffix(res.By.String(), "(owner@test)") {
		t.Fatalf("%+v %v", res, err)
	}
	unsigned := s
	unsigned.ReleaseSig = nil
	if _, err := unsigned.Verify(r.keys, at); !errors.Is(err, ErrNoReleaseSig) {
		t.Errorf("without the release key's signature: %v", err)
	}
	sshOnly := OwnerKeys{SSH: r.keys.SSH}
	if _, err := unsigned.Verify(sshOnly, at); err != nil {
		t.Errorf("a host that pins no release key: %v", err)
	}
	ns := s
	ns.SSH = r.sshSign(st, Namespace)
	if _, err := ns.Verify(r.keys, at); !errors.Is(err, ErrWrongDomain) {
		t.Errorf("signed as a manifest: %v", err)
	}
	// with a release key pinned, a manifest's own signature is not enough any more
	ms := NewStatement(manifest, at)
	old := SigFile(ms, r.sshSign(ms.Bytes(), Namespace))
	if _, err := VerifyManifest(manifest, old, sshOnly, at); err != nil {
		t.Errorf("the older form without a release key: %v", err)
	}
	if _, err := VerifyManifest(manifest, old, r.keys, at); !errors.Is(err, ErrNoReleaseSig) {
		t.Errorf("the older form with one: %v", err)
	}
}

func TestTheReleaseStatementHasOneForm(t *testing.T) {
	r := newRelRig(t)
	good := string(r.release(ApprovalLifetime).Bytes())
	back, err := ParseRelease([]byte(good))
	if err != nil || string(back.Bytes()) != good || back.Version != "abc1234" || len(back.Binaries) != 2 || back.ManifestOnly() {
		t.Fatalf("%+v %v", back, err)
	}
	lines := strings.SplitAfter(good, "\n")
	for name, s := range map[string]string{
		"empty":              "",
		"another header":     strings.Replace(good, "release-v1", "release-v2", 1),
		"an unknown line":    good + "note hello\n",
		"a line twice":       good + lines[len(lines)-2],
		"another order":      lines[0] + lines[2] + lines[1] + strings.Join(lines[3:], ""),
		"no final newline":   strings.TrimSuffix(good, "\n"),
		"a CRLF document":    strings.ReplaceAll(good, "\n", "\r\n"),
		"a time zone":        strings.Replace(good, "made 2026-12-23T09:00:00Z", "made 2026-12-23T10:00:00+01:00", 1),
		"sha256":             strings.Replace(good, "manifest sha512", "manifest sha256", 1),
		"a version of shell": strings.Replace(good, "abc1234", "$(id)", 1),
		"a short hash":       strings.Replace(good, "linux/amd64 sha512 ", "linux/amd64 sha512 0", 1),
		"no id":              strings.Replace(good, lines[1], "", 1),
	} {
		if _, err := ParseRelease([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if d := ShortDigest([]byte(good)); len(d) != 19 || d == ShortDigest(r.release(ApprovalLifetime).Bytes()) {
		t.Errorf("each release has its own digest: %q", d)
	}
}

func TestTheSignedReleaseFile(t *testing.T) {
	r := newRelRig(t)
	good := encode(t, r.approved(r.release(ApprovalLifetime)))
	s, err := ParseSignedRelease(good)
	if err != nil || !bytes.Equal(encode(t, s), good) {
		t.Fatalf("round trip: %v", err)
	}
	i := bytes.Index(good, []byte("-----BEGIN HERMES PASSKEY"))
	for name, b := range map[string][]byte{
		"no signatures":         good[:bytes.Index(good, []byte("-----BEGIN"))],
		"no owner's signature":  good[:i],
		"two owner signatures":  append(bytes.Clone(good), good[i:]...),
		"cut short":             good[:len(good)-10],
		"something after it":    append(bytes.Clone(good), "hello"...),
		"an unknown block":      append(bytes.Clone(good), "-----BEGIN X-----\nAA==\n-----END X-----\n"...),
		"another block's end":   bytes.Replace(good, []byte("END HERMES PASSKEY APPROVAL"), []byte("END SSH SIGNATURE"), 1),
		"an approval not JSON":  append(bytes.Clone(good[:i]), "-----BEGIN HERMES PASSKEY APPROVAL-----\nAAAA\n-----END HERMES PASSKEY APPROVAL-----\n"...),
		"a statement not first": append([]byte("\n"), good...),
	} {
		if _, err := ParseSignedRelease(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := (SignedRelease{Statement: s.Statement}).Encode(); err == nil {
		t.Error("a release nobody signed is not written")
	}
}

func TestTheBinaryMustBeTheOneSigned(t *testing.T) {
	r := newRelRig(t)
	rel := r.release(0)
	p := filepath.Join(t.TempDir(), "hermes")
	os.WriteFile(p, []byte("amd"), 0o600)
	if err := rel.CheckBinary(p, "linux/amd64"); err != nil {
		t.Error(err)
	}
	if err := rel.CheckBinary(p, "linux/arm64"); err == nil {
		t.Error("another platform's binary")
	}
	if err := rel.CheckBinary(p, "linux/riscv64"); err == nil {
		t.Error("a platform the release does not name")
	}
}

func TestOwnerKeysWithAPasskey(t *testing.T) {
	r := newRelRig(t)
	ssh := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(r.keys.SSH[0].Blob) + " owner@test"
	pass, rel := r.pass.Public().Line(), r.signer.Public().Line()
	load := func(lines ...string) (OwnerKeys, error) {
		p := filepath.Join(t.TempDir(), "owner.keys")
		os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
		return LoadOwnerKeys(p)
	}
	k, err := load(ssh, "# the phone's", pass, rel)
	if err != nil || len(k.All()) != 3 || k.Passkeys[0].RPID != site || !bytes.Equal(k.Passkeys[0].CredentialID, r.pass.Cred) || k.Release[0].Comment != "ws" {
		t.Fatalf("%+v %v", k, err)
	}
	if _, err := load(ssh, rel); err != nil {
		t.Errorf("a release key without a passkey: %v", err)
	}
	other := func() string { return trusttest.New(site).Public().Line() }
	for name, lines := range map[string][]string{
		"a passkey without a release key": {ssh, pass},
		"no SSH key":                      {pass, rel},
		"only a release key":              {rel},
		"a passkey twice":                 {ssh, pass, pass, rel},
		"too many owner keys":             {ssh, pass, other(), other(), other(), other(), other(), other(), rel},
		"a type that lies":                {ssh, strings.Replace(rel, TypeRelease, TypePasskey, 1)},
		"a passkey cut short":             {ssh, rel, pass[:200]},
	} {
		if _, err := load(lines...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMakingAPasskey(t *testing.T) {
	p := trusttest.New(site)
	got, err := PasskeyFromAttested(site, p.Attested(-50), "phone")
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParsePasskey(got.Line())
	if err != nil || back.Fingerprint() != p.Public().Fingerprint() || back.Comment != "phone" {
		t.Fatalf("%+v %v", back, err)
	}
	ch := []byte("test")
	if _, err := VerifyApproval(ch, p.Approve(ch), []Passkey{back}); err != nil {
		t.Error(err)
	}
	unverified := *p
	unverified.Flags = 0x01
	whole := p.Attested(-50)
	for name, c := range map[string]struct {
		site string
		data []byte
	}{
		"ML-DSA-65":         {site, p.Attested(-49)},
		"ES256":             {site, p.Attested(-7)},
		"another site":      {"other.example.org", whole},
		"no user verified":  {site, unverified.Attested(-50)},
		"cut short":         {site, whole[:len(whole)-1]},
		"no key":            {site, whole[:60]},
		"empty":             {site, nil},
		"not a host name":   {"https://" + site, whole},
		"a sign-in instead": {site, p.Approve(ch).AuthenticatorData},
	} {
		if _, err := PasskeyFromAttested(c.site, c.data, ""); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for i := range whole { // every truncation is refused, none panics
		if _, err := PasskeyFromAttested(site, whole[:i], ""); err == nil {
			t.Fatalf("cut at %d: accepted", i)
		}
	}
}

func TestTheReleaseKeyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "release.key")
	k, err := GenerateReleaseKey(p, "ws")
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %o", st.Mode().Perm())
	}
	if _, err := GenerateReleaseKey(p, "ws"); err == nil || !strings.Contains(err.Error(), "never replaced") {
		t.Errorf("%v", err)
	}
	back, err := LoadReleaseKey(p, "ws")
	if err != nil || back.Public().Line() != k.Public().Line() {
		t.Fatalf("%v", err)
	}
	os.Chmod(p, 0o640)
	if _, err := LoadReleaseKey(p, ""); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Errorf("a key others can read: %v", err)
	}
}

func TestTheHostsLine(t *testing.T) {
	r := newRelRig(t)
	rel := r.release(ApprovalLifetime)
	if got, err := ParseRelease(rel.Bytes()); err != nil || !slices.Equal(got.Hosts, []string{"a", "b"}) {
		t.Errorf("%v %v", got.Hosts, err)
	}
	for _, hosts := range [][]string{{"a", "a"}, {"a", ""}, {"A"}, {"a\tb"}} {
		rel.Hosts = hosts
		if _, err := ParseRelease(rel.Bytes()); err == nil {
			t.Errorf("%q is accepted", hosts)
		}
	}
	rel.Hosts = nil
	if err := rel.CheckTime(at); err == nil {
		t.Error("a release to approve that names no hosts")
	}
}

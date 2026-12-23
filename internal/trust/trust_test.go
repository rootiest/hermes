// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package trust

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testKey is an owner key with its private half, signing as ssh-keygen -Y sign does: a plain ed25519 key, or a FIDO2 one whose token is simulated.
type testKey struct {
	pub     PublicKey
	priv    ed25519.PrivateKey
	sk      bool
	flags   byte
	sigType string // the type the signature names, when a test wants it to lie
}

func newTestKey(t *testing.T, sk bool) *testKey {
	t.Helper()
	pk, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var blob []byte
	if sk {
		blob = appendString(blob, []byte(TypeSKEd25519))
		blob = appendString(blob, pk)
		blob = appendString(blob, []byte("ssh:"))
	} else {
		blob = appendString(blob, []byte(TypeEd25519))
		blob = appendString(blob, pk)
	}
	k, err := parseKeyBlob(blob)
	if err != nil {
		t.Fatal(err)
	}
	k.Comment = "test@owner"
	return &testKey{pub: k, priv: priv, sk: sk, flags: skUserPresent}
}

func (k *testKey) line() string {
	return k.pub.Type + " " + base64.StdEncoding.EncodeToString(k.pub.Blob) + " " + k.pub.Comment
}

// sign makes the armored signature of msg for namespace, as PROTOCOL.sshsig and PROTOCOL.u2f describe.
func (k *testKey) sign(msg []byte, namespace string) []byte {
	h := sha512.Sum512(msg)
	signed := []byte(sigMagic)
	signed = appendString(signed, []byte(namespace))
	signed = appendString(signed, nil)
	signed = appendString(signed, []byte("sha512"))
	signed = appendString(signed, h[:])
	var sig []byte
	sigType := k.pub.Type
	if k.sigType != "" {
		sigType = k.sigType
	}
	if k.sk {
		app := sha256.Sum256([]byte(k.pub.Application))
		data := sha256.Sum256(signed)
		m := append(app[:], k.flags)
		m = binary.BigEndian.AppendUint32(m, 7)
		m = append(m, data[:]...)
		sig = appendString(sig, []byte(sigType))
		sig = appendString(sig, ed25519.Sign(k.priv, m))
		sig = append(sig, k.flags)
		sig = binary.BigEndian.AppendUint32(sig, 7)
	} else {
		sig = appendString(sig, []byte(sigType))
		sig = appendString(sig, ed25519.Sign(k.priv, signed))
	}
	blob := []byte(sigMagic)
	blob = binary.BigEndian.AppendUint32(blob, 1)
	blob = appendString(blob, k.pub.Blob)
	blob = appendString(blob, []byte(namespace))
	blob = appendString(blob, nil)
	blob = appendString(blob, []byte("sha512"))
	blob = appendString(blob, sig)
	b64 := base64.StdEncoding.EncodeToString(blob)
	var out strings.Builder
	out.WriteString(armorBegin + "\n")
	for len(b64) > 70 {
		out.WriteString(b64[:70] + "\n")
		b64 = b64[70:]
	}
	out.WriteString(b64 + "\n" + armorEnd + "\n")
	return []byte(out.String())
}

func (k *testKey) signManifest(manifest []byte, at time.Time) []byte {
	s := NewStatement(manifest, at)
	return SigFile(s, k.sign(s.Bytes(), Namespace))
}

var t0 = time.Date(2026, 10, 18, 16, 0, 0, 0, time.UTC)

func TestAManifestSignatureIsCheckedAgainstTheOwnerKeys(t *testing.T) {
	manifest := []byte("version: 1\nhosts: {}\n")
	for _, sk := range []bool{false, true} {
		owner, backup, stranger := newTestKey(t, sk), newTestKey(t, sk), newTestKey(t, sk)
		keys := OwnerKeys{SSH: []PublicKey{owner.pub, backup.pub}}
		sig := owner.signManifest(manifest, t0)
		res, err := VerifyManifest(manifest, sig, keys, t0.Add(time.Minute))
		if err != nil || !res.Signed.Equal(t0) || res.By.Fingerprint() != owner.pub.Fingerprint() {
			t.Fatalf("sk=%v: %+v %v", sk, res, err)
		}
		if _, err := VerifyManifest(manifest, backup.signManifest(manifest, t0), keys, t0); err != nil {
			t.Errorf("sk=%v: the backup key: %v", sk, err)
		}
		statement, armored, _ := strings.Cut(string(sig), armorBegin)
		armored = armorBegin + armored
		otherNS := SigFile(NewStatement(manifest, t0), owner.sign([]byte(statement), "git"))
		later := strings.Replace(string(sig), "signed 2026-10-18T16:00:00Z", "signed 2026-10-19T16:00:00Z", 1)
		for name, c := range map[string]struct {
			manifest, sig []byte
			want          error
		}{
			"another manifest":              {[]byte("version: 1\nhosts: {x: {}}\n"), sig, nil},
			"a key that is not pinned":      {manifest, stranger.signManifest(manifest, t0), ErrUnknownKey},
			"another namespace":             {manifest, otherNS, ErrWrongDomain},
			"no signature":                  {manifest, NewStatement(manifest, t0).Bytes(), ErrMalformed},
			"a signature that is not armor": {manifest, append(NewStatement(manifest, t0).Bytes(), "hello"...), ErrMalformed},
			"not a signature file":          {manifest, []byte(armored), nil},
			"signed in the future":          {manifest, owner.signManifest(manifest, t0.Add(2*time.Hour)), nil},
		} {
			_, err := VerifyManifest(c.manifest, c.sig, keys, t0)
			if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
				t.Errorf("sk=%v %s: %v, want %v", sk, name, err, c.want)
			}
		}
		if _, err := VerifyManifest(manifest, []byte(later), keys, t0.Add(48*time.Hour)); !errors.Is(err, ErrBadSig) {
			t.Errorf("sk=%v: a time that was changed: %v", sk, err)
		}
		// a flipped bit anywhere in the signature
		b := bytes.Clone(sig)
		i := bytes.Index(b, []byte(armorBegin)) + len(armorBegin) + 40
		b[i] ^= 'A' ^ 'B'
		if b[i] == '\n' {
			b[i] = 'C'
		}
		if _, err := VerifyManifest(manifest, b, keys, t0); err == nil {
			t.Errorf("sk=%v: a changed signature", sk)
		}
	}
}

func TestAFIDOSignatureNeedsTheTokenTouched(t *testing.T) {
	manifest := []byte("version: 1\n")
	k := newTestKey(t, true)
	k.flags = 0x04 // user verified, not present
	if _, err := VerifyManifest(manifest, k.signManifest(manifest, t0), OwnerKeys{SSH: []PublicKey{k.pub}}, t0); !errors.Is(err, ErrNoPresence) {
		t.Errorf("%v", err)
	}
	// a plain key's signature cannot be passed off as from the token, nor the reverse: the key in the signature is what is matched
	plain := newTestKey(t, false)
	plain.pub.Blob = k.pub.Blob
	if _, err := VerifyManifest(manifest, plain.signManifest(manifest, t0), OwnerKeys{SSH: []PublicKey{k.pub}}, t0); err == nil {
		t.Error("a plain signature under the token's key")
	}
}

func TestTheStatementHasOneForm(t *testing.T) {
	manifest := []byte("x")
	k := newTestKey(t, false)
	good := string(k.signManifest(manifest, t0))
	for name, sig := range map[string]string{
		"upper-case hex":  strings.Replace(good, "sha256 ", "sha256 "+strings.ToUpper(NewStatement(manifest, t0).SHA256)+"\nx", 1),
		"another header":  strings.Replace(good, "hermes-manifest-v1", "hermes-manifest-v2", 1),
		"a time zone":     strings.Replace(good, "16:00:00Z", "18:00:00+02:00", 1),
		"no signed line":  strings.Replace(good, "signed ", "sined ", 1),
		"short sha256":    strings.Replace(good, "sha256 ", "sha256 ab", 1),
		"only two lines":  "hermes-manifest-v1\nsha256 " + NewStatement(manifest, t0).SHA256 + "\n",
		"empty":           "",
		"a CRLF document": strings.ReplaceAll(good, "\n", "\r\n"),
	} {
		if _, err := VerifyManifest(manifest, []byte(sig), OwnerKeys{SSH: []PublicKey{k.pub}}, t0); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// properly signed, but not in the one form: the same instant written another way, or with a fraction
	for _, when := range []string{"2026-10-18T18:00:00+02:00", "2026-10-18T16:00:00.5Z"} {
		st := "hermes-manifest-v1\nsha256 " + NewStatement(manifest, t0).SHA256 + "\nsigned " + when + "\n"
		sig := append([]byte(st), k.sign([]byte(st), Namespace)...)
		if _, err := VerifyManifest(manifest, sig, OwnerKeys{SSH: []PublicKey{k.pub}}, t0); err == nil || !strings.Contains(err.Error(), "one form") {
			t.Errorf("signed %s: %v", when, err)
		}
	}
	if at, err := SignedAt([]byte(good)); err != nil || !at.Equal(t0) {
		t.Errorf("%v %v", at, err)
	}
}

func TestOwnerKeysFile(t *testing.T) {
	dir := t.TempDir()
	a, b := newTestKey(t, true), newTestKey(t, false)
	write := func(body string, mode os.FileMode) string {
		p := filepath.Join(dir, "owner.keys")
		os.WriteFile(p, []byte(body), 0o600)
		os.Chmod(p, mode)
		return p
	}
	keys, err := LoadOwnerKeys(write("# the owner's tokens\n"+a.line()+"\n\n"+b.line()+"\n", 0o644))
	if err != nil || len(keys.SSH) != 2 || keys.SSH[0].Type != TypeSKEd25519 || keys.SSH[0].Application != "ssh:" || keys.SSH[1].Comment != "test@owner" {
		t.Fatalf("%+v %v", keys, err)
	}
	for name, c := range map[string]struct {
		body string
		mode os.FileMode
	}{
		"writable by the group": {a.line(), 0o664},
		"none":                  {"# nothing\n", 0o644},
		"twice":                 {a.line() + "\n" + a.line(), 0o644},
		"an RSA key":            {"ssh-rsa " + base64.StdEncoding.EncodeToString(appendString(nil, []byte("ssh-rsa"))) + " x", 0o644},
		"a type that lies":      {strings.Replace(b.line(), TypeEd25519, TypeSKEd25519, 1), 0o644},
		"options":               {`restrict ` + a.line(), 0o644},
		"eight":                 {someKeys(t, maxOwnerKeys+1), 0o644},
	} {
		if _, err := LoadOwnerKeys(write(c.body, c.mode)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := LoadOwnerKeys(filepath.Join(dir, "nope")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a missing file is ErrNotExist, so a caller can tell it from a bad one: %v", err)
	}
}

// OpenSSH itself agrees: what ssh-keygen -Y sign makes verifies here, and what is made here (FIDO2 included) verifies with ssh-keygen -Y verify.
func TestAgainstOpenSSH(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	dir := t.TempDir()
	key := filepath.Join(dir, "owner")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "owner@test", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	pubLine, _ := os.ReadFile(key + ".pub")
	pub, err := ParseAuthorizedKey(string(pubLine))
	if err != nil {
		t.Fatal(err)
	}
	manifest := []byte("version: 1\nhosts: {a: {}}\n")
	s := NewStatement(manifest, t0)
	msg := filepath.Join(dir, "statement")
	os.WriteFile(msg, s.Bytes(), 0o600)
	if out, err := exec.Command("ssh-keygen", "-Y", "sign", "-n", Namespace, "-f", key, msg).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	armored, _ := os.ReadFile(msg + ".sig")
	if res, err := VerifyManifest(manifest, SigFile(s, armored), OwnerKeys{SSH: []PublicKey{pub}}, t0); err != nil || !strings.HasSuffix(res.By.String(), "(owner@test)") {
		t.Errorf("ssh-keygen's signature: %+v %v", res, err)
	}
	if fp, err := exec.Command("ssh-keygen", "-l", "-f", key+".pub").Output(); err != nil || !strings.Contains(string(fp), pub.Fingerprint()) {
		t.Errorf("the fingerprint is ssh-keygen's: %s vs %s", fp, pub.Fingerprint())
	}
	for _, sk := range []bool{false, true} {
		k := newTestKey(t, sk)
		allowed := filepath.Join(dir, "allowed")
		os.WriteFile(allowed, []byte("owner "+k.line()+"\n"), 0o600)
		sigPath := filepath.Join(dir, "made-here.sig")
		os.WriteFile(sigPath, k.sign(s.Bytes(), Namespace), 0o600)
		cmd := exec.Command("ssh-keygen", "-Y", "verify", "-f", allowed, "-I", "owner", "-n", Namespace, "-s", sigPath)
		cmd.Stdin = bytes.NewReader(s.Bytes())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("sk=%v: ssh-keygen refuses the signature made here: %v %s", sk, err, out)
		}
	}
}

func TestOnlyVersionOneSignaturesAreRead(t *testing.T) {
	manifest := []byte("x")
	k := newTestKey(t, false)
	st := NewStatement(manifest, t0)
	armored := string(k.sign(st.Bytes(), Namespace))
	body := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(armored), armorBegin), armorEnd)
	blob, _ := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(body), ""))
	binary.BigEndian.PutUint32(blob[len(sigMagic):], 2)
	v2 := armorBegin + "\n" + base64.StdEncoding.EncodeToString(blob) + "\n" + armorEnd + "\n"
	if _, err := VerifyManifest(manifest, SigFile(st, []byte(v2)), OwnerKeys{SSH: []PublicKey{k.pub}}, t0); !errors.Is(err, ErrMalformed) {
		t.Errorf("%v", err)
	}
}

// the signature must name its key's own type: a valid ed25519 signature labelled as anything else is refused, for a plain key and a token alike
func TestTheSignatureNamesItsKeysType(t *testing.T) {
	manifest := []byte("x")
	for _, c := range []struct {
		sk      bool
		sigType string
	}{
		{false, "ssh-rsa"},
		{false, TypeSKEd25519},
		{true, TypeEd25519},
		{true, "sk-ecdsa-sha2-nistp256@openssh.com"},
	} {
		k := newTestKey(t, c.sk)
		if _, err := VerifyManifest(manifest, k.signManifest(manifest, t0), OwnerKeys{SSH: []PublicKey{k.pub}}, t0); err != nil {
			t.Fatalf("sk=%v: the honest signature: %v", c.sk, err)
		}
		k.sigType = c.sigType
		if _, err := VerifyManifest(manifest, k.signManifest(manifest, t0), OwnerKeys{SSH: []PublicKey{k.pub}}, t0); !errors.Is(err, ErrMalformed) {
			t.Errorf("sk=%v labelled %s: %v", c.sk, c.sigType, err)
		}
	}
}

// A real FIDO2 signature (yubikey5-satellite, touched, 2026-10-18) of a dummy manifest: what a token makes, not what the simulated one above makes.
func TestARealTokenSignature(t *testing.T) {
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", "fido2", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	manifest, sig := read("manifest.yaml"), read("manifest.yaml.sig")
	owner, err := ParseAuthorizedKey(string(read("owner.pub")))
	if err != nil || owner.Type != TypeSKEd25519 {
		t.Fatalf("%+v %v", owner, err)
	}
	at := time.Date(2026, 10, 18, 21, 45, 2, 0, time.UTC)
	res, err := VerifyManifest(manifest, sig, OwnerKeys{SSH: []PublicKey{owner}}, at.Add(time.Hour))
	if err != nil || !res.Signed.Equal(at) || res.By.Fingerprint() != "SHA256:WW7kZfshD/kebbBuwXlzyeu4SJioIl7IfjXu8GvcXcA" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := VerifyManifest(append(bytes.Clone(manifest), '#'), sig, OwnerKeys{SSH: []PublicKey{owner}}, at); err == nil {
		t.Error("a changed manifest")
	}
	if _, err := VerifyManifest(manifest, sig, OwnerKeys{SSH: []PublicKey{newTestKey(t, true).pub}}, at); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("another token: %v", err)
	}
	// the flags byte the token signed: clearing "user present" breaks the signature, it does not pass as untouched-but-valid
	statement, armored, _ := strings.Cut(string(sig), armorBegin)
	body := strings.TrimSuffix(strings.TrimSpace(armored), armorEnd)
	blob, _ := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(body), ""))
	flagsAt := len(blob) - 5 // the signature ends with flags (1 byte) and counter (4)
	if blob[flagsAt]&skUserPresent == 0 {
		t.Fatalf("the token's flags %#x do not say it was touched", blob[flagsAt])
	}
	blob[flagsAt] &^= skUserPresent
	forged := statement + armorBegin + "\n" + base64.StdEncoding.EncodeToString(blob) + "\n" + armorEnd + "\n"
	if _, err := VerifyManifest(manifest, []byte(forged), OwnerKeys{SSH: []PublicKey{owner}}, at); !errors.Is(err, ErrBadSig) {
		t.Errorf("flags changed after signing: %v", err)
	}
}

// someKeys is n SSH keys' lines, all different.
func someKeys(t *testing.T, n int) string {
	var b strings.Builder
	for range n {
		b.WriteString(newTestKey(t, false).line() + "\n")
	}
	return b.String()
}

func TestSevenOwnerKeysMayBePinned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner.keys")
	if err := os.WriteFile(path, []byte(someKeys(t, 7)), 0o644); err != nil {
		t.Fatal(err)
	}
	if keys, err := LoadOwnerKeys(path); err != nil || len(keys.SSH) != 7 {
		t.Errorf("%d keys, %v", len(keys.SSH), err)
	}
}

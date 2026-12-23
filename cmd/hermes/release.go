// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/release"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

const releaseUsage = `usage:
  hermes release keygen [--release-key FILE] [--comment NAME]
        make this workstation's release key (never replaces one) and FILE.pub, which the hosts pin
  hermes release keys [FILE]
        the keys pinned in FILE (default ~/.config/hermes/owner.keys): their kind and fingerprint; exit 1 if a host would refuse the file
  hermes release sign --key SSHKEY [--release-key FILE] [--version V --binary OS/ARCH=FILE ...] [--out FILE] MANIFEST
        sign a release at the workstation, with the owner's SSH key (a hardware token asks for a touch) and the release key; no --binary: the manifest only
  hermes release deploy --manifest FILE [--release-key FILE] [--version V --binary OS/ARCH=FILE ...] [--repo DIR] [--source TEXT ...] HOST ...
        send a release to the hosts, ask the owner to approve it with a passkey, and install it, the first host alone first (make deploy APPROVE=1)
  hermes release unpack --host NAME STAGE
        write the installer inside this binary into a stage (a host runs this on a release that was approved)
docs/passkey-deploys.md describes all of it.
`

// defaultReleaseKey is where the workstation keeps its release key.
func defaultReleaseKey() string {
	if p := os.Getenv("HERMES_RELEASE_KEY"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "hermes", "release.key")
}

// listFlag is a flag given more than once.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(s string) error { *l = append(*l, s); return nil }

// binaries reads OS/ARCH=FILE flags.
func binaries(list []string) (map[string]string, error) {
	out := map[string]string{}
	for _, b := range list {
		p, file, ok := strings.Cut(b, "=")
		if !ok || file == "" || !strings.Contains(p, "/") {
			return nil, fmt.Errorf("--binary is OS/ARCH=FILE, not %q", b)
		}
		if out[p] != "" {
			return nil, fmt.Errorf("--binary names %s twice, and a release has one binary for each platform", p)
		}
		out[p] = file
	}
	return out, nil
}

func runRelease(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelp(args[0]) {
		fmt.Fprint(stdout, releaseUsage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	sub := args[0]
	fs := flag.NewFlagSet("release "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, releaseUsage); fs.PrintDefaults() }
	fail := func(err error) int {
		fmt.Fprintf(stderr, "hermes release %s: %v\n", sub, err)
		return 1
	}
	parse := func(min, max int) bool {
		if fs.Parse(args[1:]) != nil {
			return false
		}
		if fs.NArg() < min || (max >= 0 && fs.NArg() > max) {
			fs.Usage()
			return false
		}
		return true
	}
	switch sub {
	case "keygen":
		path := fs.String("release-key", defaultReleaseKey(), "the release key file (default $HERMES_RELEASE_KEY)")
		comment := fs.String("comment", hostname(), "a name for the key, in its public half")
		if !parse(0, 0) {
			return 2
		}
		k, err := trust.GenerateReleaseKey(*path, *comment)
		if err != nil {
			return fail(err)
		}
		if err := replaceFile(*path+".pub", []byte(k.Public().Line()+"\n"), 0o644); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "%s %s: %s (pin %s.pub on the hosts: docs/passkey-deploys.md)\n", trust.TypeRelease, k.Public().Fingerprint(), *path, *path)
		return 0
	case "keys":
		if !parse(0, 1) {
			return 2
		}
		path := defaultOwnerKeys()
		if fs.NArg() == 1 {
			path = fs.Arg(0)
		}
		keys, err := trust.LoadOwnerKeys(path)
		if err != nil {
			return fail(err)
		}
		for _, k := range keys.All() {
			kind := "ssh"
			switch k.(type) {
			case trust.Passkey:
				kind = trust.TypePasskey
			case trust.ReleaseKey:
				kind = trust.TypeRelease
			}
			fmt.Fprintf(stdout, "%s\t%s\n", kind, k)
		}
		return 0
	case "sign":
		key := fs.String("key", os.Getenv("HERMES_SIGN_KEY"), "the owner's SSH private key, or FIDO2 key handle (default $HERMES_SIGN_KEY)")
		relKey := fs.String("release-key", "", "the workstation's release key; none: signed by the owner's key alone")
		ver := fs.String("version", "", "the Hermes version of the binaries")
		out := fs.String("out", "", "where to write the signature (default MANIFEST.sig)")
		var bins listFlag
		fs.Var(&bins, "binary", "a Hermes binary, as OS/ARCH=FILE; may be repeated")
		if !parse(1, 1) {
			return 2
		}
		if *key == "" {
			fs.Usage()
			return 2
		}
		if *out == "" {
			*out = fs.Arg(0) + ".sig"
		}
		if err := signRelease(*key, *relKey, *ver, bins, fs.Arg(0), *out, stdout, stderr); err != nil {
			return fail(err)
		}
		return 0
	case "deploy":
		man := fs.String("manifest", "", "the manifest to ship")
		relKey := fs.String("release-key", defaultReleaseKey(), "the workstation's release key (default $HERMES_RELEASE_KEY)")
		ver := fs.String("version", "", "the Hermes version of the binaries")
		repo := fs.String("repo", "", "a Hermes checkout at the version shipped, for the list of commits")
		dry := fs.Bool("dry-run", false, "check and print the plan; ask nobody and send nothing")
		var bins, source listFlag
		fs.Var(&bins, "binary", "a Hermes binary, as OS/ARCH=FILE; may be repeated; none: the manifest only")
		fs.Var(&source, "source", "where the release comes from, for the page; may be repeated")
		if !parse(1, -1) {
			return 2
		}
		if *man == "" {
			fs.Usage()
			return 2
		}
		d, err := newDeploy(*man, *relKey, *ver, bins, fs.Args(), stdout)
		if err != nil {
			return fail(err)
		}
		d.Source = source
		d.Changes = manifestChanges(d.Manifest)
		if *repo != "" {
			d.Commits = func(running []string) []string { return commitsSince(*repo, running) }
		}
		if *dry {
			fmt.Fprintf(stdout, "deploy: would send %s to %s host(s) and ask for approval on https://%s; dry run, nothing changed\n", d.Version, strconv.Itoa(len(d.Targets)), d.Site)
			return 0
		}
		// A closed terminal ends it as Ctrl-C does, so nothing is left to approve; one started to outlive its terminal (nohup) goes on. A reader of its
		// output that is gone must not end it halfway.
		ends := []os.Signal{os.Interrupt, syscall.SIGTERM}
		if !signal.Ignored(syscall.SIGHUP) {
			ends = append(ends, syscall.SIGHUP)
		}
		signal.Ignore(syscall.SIGPIPE)
		ctx, stop := signal.NotifyContext(context.Background(), ends...)
		defer stop()
		if err := d.Run(ctx); err != nil {
			return fail(err)
		}
		return 0
	case "unpack":
		host := fs.String("host", "", "this host's name in the manifest")
		if !parse(1, 1) {
			return 2
		}
		if err := release.Unpack(fs.Arg(0), *host); err != nil {
			return fail(err)
		}
		return 0
	}
	fmt.Fprintf(stderr, "hermes release: unknown subcommand %q\n\n%s", sub, releaseUsage)
	return 2
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "workstation"
	}
	return h
}

// readManifest reads a manifest to ship and checks it.
func readManifest(path string) ([]byte, *manifest.Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	m, err := manifest.Parse(bytes.NewReader(raw))
	if err == nil {
		err = m.Validate()
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return raw, m, nil
}

// releaseVersion is the version a release is signed as: the binaries', or the manifest's own for one without.
func releaseVersion(ver string, bins map[string]string, manifestPath string) (string, error) {
	if len(bins) == 0 {
		return "manifest-" + fileSHA256(manifestPath)[:12], nil
	}
	if ver == "" {
		return "", errors.New("--binary needs --version")
	}
	return ver, nil
}

func signRelease(key, relKey, ver string, binList []string, manifestPath, out string, stdout, stderr io.Writer) error {
	raw, _, err := readManifest(manifestPath)
	if err != nil {
		return err
	}
	bins, err := binaries(binList)
	if err != nil {
		return err
	}
	if ver, err = releaseVersion(ver, bins, manifestPath); err != nil {
		return err
	}
	sums := map[string]string{}
	for p, f := range bins {
		if sums[p], err = trust.FileSHA512(f); err != nil {
			return err
		}
	}
	rel := trust.NewRelease(ver, raw, sums, time.Now(), 0)
	s := trust.SignedRelease{Statement: rel.Bytes(), Release: rel}
	var check trust.OwnerKeys
	if relKey != "" {
		signer, err := trust.LoadReleaseKey(relKey, "")
		if err != nil {
			return err
		}
		if s.ReleaseSig, err = signer.Sign(s.Statement); err != nil {
			return err
		}
		check.Release = []trust.ReleaseKey{signer.Public()}
	}
	if s.SSH, err = sshSign(key, trust.ReleaseNamespace, s.Statement, stderr); err != nil {
		return err
	}
	sig, err := s.Encode()
	if err != nil {
		return err
	}
	by := "an SSH key"
	if line, err := os.ReadFile(key + ".pub"); err == nil {
		pub, err := trust.ParseAuthorizedKey(string(line))
		if err != nil {
			return fmt.Errorf("%s.pub: %w", key, err)
		}
		check.SSH = []trust.PublicKey{pub}
		if _, err := trust.VerifyManifest(raw, sig, check, time.Now()); err != nil {
			return fmt.Errorf("the new signature does not verify with %s.pub: %w", key, err)
		}
		by = pub.String()
	}
	if relKey != "" {
		by += " and the release key " + check.Release[0].Fingerprint()
	}
	if err := replaceFile(out, sig, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "signed %s (digest %s) by %s at %s: %s\n", rel.Version, trust.ShortDigest(s.Statement), by, rel.Made.Format(time.RFC3339), out)
	return nil
}

// newDeploy checks what can be checked here and works out who is asked. A Home Assistant OS host is left out: its add-on serves no API.
func newDeploy(manifestPath, relKey, ver string, binList, hosts []string, stdout io.Writer) (*release.Deploy, error) {
	raw, m, err := readManifest(manifestPath)
	if err != nil {
		return nil, err
	}
	if m.Release == nil {
		return nil, errors.New("the manifest has no release section, so no host takes a release this way (docs/passkey-deploys.md)")
	}
	bins, err := binaries(binList)
	if err != nil {
		return nil, err
	}
	if ver, err = releaseVersion(ver, bins, manifestPath); err != nil {
		return nil, err
	}
	signer, err := trust.LoadReleaseKey(relKey, "")
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no release key at %s (hermes release keygen makes one; docs/passkey-deploys.md)", relKey)
	}
	if err != nil {
		return nil, err
	}
	d := &release.Deploy{Version: ver, Manifest: raw, Binaries: bins, Signer: signer, Site: m.Release.Site, Out: stdout, Client: &http.Client{}}
	target := func(name string) release.Target {
		return release.Target{Name: name, URL: "http://" + net.JoinHostPort(m.Hosts[name].Tailnet, strconv.Itoa(api.DefaultPort))}
	}
	for _, h := range hosts {
		host, ok := m.Hosts[h]
		switch {
		case !ok:
			return nil, fmt.Errorf("%s is not a host in the manifest", h)
		case !host.ServesAPI():
			d.Skipped = append(d.Skipped, h+": a Home Assistant OS host needs a deploy from the workstation (docs/haos.md)")
			fmt.Fprintf(stdout, "deploy: %s\n", d.Skipped[len(d.Skipped)-1])
		default:
			d.Targets = append(d.Targets, target(h))
		}
	}
	if len(d.Targets) == 0 {
		return nil, errors.New("no host is left to deploy to")
	}
	for _, h := range m.Release.Hosts {
		d.Pages = append(d.Pages, target(h))
	}
	return d, nil
}

// maxCommits and maxChanges are how much the approval page shows.
const (
	maxCommits = 100
	maxChanges = 200 << 10
)

// commitsSince lists what a checkout has that the hosts do not run yet: since the version that is furthest behind.
func commitsSince(repo string, running []string) []string {
	git := func(args ...string) ([]string, error) {
		out, err := exec.Command("git", append([]string{"-C", repo, "log", "--no-decorate", "--no-show-signature", "--format=%h %s"}, args...)...).Output()
		return strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' }), err
	}
	slices.Sort(running)
	var most, notes []string
	for _, v := range slices.Compact(running) {
		rev := strings.TrimSuffix(v, "-dirty")
		if strings.HasPrefix(rev, "-") {
			continue
		}
		ahead, err := git(rev + "..HEAD")
		if err != nil {
			notes = append(notes, "unknown: a host runs "+v+", which is not in this repository")
			continue
		}
		if back, err := git("HEAD.." + rev); err == nil && len(back) > 0 {
			notes = append(notes, fmt.Sprintf("GOES BACK: a host runs %s, which has %d commits this release does not", v, len(back)))
		}
		if len(ahead) > len(most) {
			most = ahead
		}
	}
	if n := len(most); n > maxCommits {
		most = append(most[:maxCommits:maxCommits], fmt.Sprintf("and %d more", n-maxCommits))
	}
	return append(notes, most...)
}

// manifestChanges is the diff from each manifest in use to the new one.
func manifestChanges(next []byte) func(map[string][]byte) string {
	return func(inUse map[string][]byte) string {
		by := map[string][]string{}
		for h, m := range inUse {
			by[string(m)] = append(by[string(m)], h)
		}
		var parts []string
		for m, hosts := range by {
			if m == string(next) {
				continue
			}
			slices.Sort(hosts)
			parts = append(parts, "# on "+strings.Join(hosts, ", ")+"\n"+textDiff([]byte(m), next))
		}
		slices.Sort(parts)
		out := strings.Join(parts, "\n")
		if len(out) > maxChanges {
			out = strings.ToValidUTF8(out[:maxChanges], "") + "\n# CUT HERE: the rest of the changes is not shown\n"
		}
		return out
	}
}

// textDiff is `git diff` of two texts, without its header.
func textDiff(a, b []byte) string {
	dir, err := os.MkdirTemp("", "hermes-diff-")
	if err != nil {
		return "# the changes could not be worked out: " + err.Error()
	}
	defer os.RemoveAll(dir)
	pa, pb := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := errors.Join(os.WriteFile(pa, a, 0o600), os.WriteFile(pb, b, 0o600)); err != nil {
		return "# the changes could not be worked out: " + err.Error()
	}
	out, err := exec.Command("git", "diff", "--no-index", "--no-color", "--no-ext-diff", "--no-textconv", pa, pb).Output()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1: they differ
		return "# the changes could not be worked out: " + err.Error()
	}
	if i := bytes.Index(out, []byte("\n@@")); i >= 0 {
		out = out[i+1:]
	}
	return string(out)
}

// startRelease gives the API what a deploy approved with a passkey needs on this host, and serves the approval page where the manifest says so.
func startRelease(ctx context.Context, m *manifest.Manifest, self, manifestPath string, srv *api.Server, notifier *notify.Engine) (func(), error) {
	if m.Release == nil {
		return func() {}, nil
	}
	srv.Release = append(srv.Release, &release.Host{
		Self: self, Version: version, Platform: platform(), Site: m.Release.Site, Root: dataDir(), ManifestPath: manifestPath, KeysPath: defaultOwnerKeys(),
		Start: release.SystemdRun,
	})
	if !slices.Contains(m.Release.Hosts, self) {
		return func() {}, nil
	}
	page := &release.Page{Site: m.Release.Site, KeysPath: defaultOwnerKeys()}
	if notifier != nil {
		page.Notify = func(ctx context.Context, title, body, link string) error {
			sev := manifest.SeverityNotice
			if link != "" { // it waits for the owner, for minutes
				sev = manifest.SeverityWarn
			}
			rc, err := notifier.Send(ctx, notify.Message{Source: self + "/release", Severity: sev, Title: title, Body: body, Link: link, NoDedupe: true, NoQueue: link != ""})
			if err != nil || rc.Status == state.NotifyDelivered {
				return err
			}
			if link == "" && (rc.Status == state.NotifyQueued || rc.Status == state.NotifyHeld) { // how a deploy ended is still worth reading later
				return nil
			}
			return fmt.Errorf("%s: %s", rc.Status, rc.Error)
		}
	}
	srv.Release = append(srv.Release, page)
	hs := &http.Server{Handler: page.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second}
	addr := net.JoinHostPort(m.Hosts[self].Tailnet, strconv.Itoa(m.Release.ListenPort()))
	go func() {
		ln, err := listenRetry(ctx, addr)
		if err != nil {
			return
		}
		log.Printf("hermes: the approval page is on %s for https://%s", ln.Addr(), m.Release.Site)
		_ = hs.Serve(ln)
	}()
	return func() { _ = hs.Close() }, nil
}

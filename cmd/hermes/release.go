// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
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
	"unicode"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
	"git.rootiest.dev/rootiest/hermes/internal/notify"
	"git.rootiest.dev/rootiest/hermes/internal/release"
	"git.rootiest.dev/rootiest/hermes/internal/state"
	"git.rootiest.dev/rootiest/hermes/internal/trust"
)

// changelog is deploy/changelog.sh's text in base64, set at build time like version; empty in a plain go build.
var changelog string

const releaseUsage = `usage:
  hermes release keygen [--release-key FILE] [--comment NAME]
        make this workstation's release key (never replaces one) and FILE.pub, which the hosts pin
  hermes release keys [FILE]
        the keys pinned in FILE (default ~/.config/hermes/owner.keys): their kind and fingerprint; exit 1 if a host would refuse the file
  hermes release sign --key SSHKEY [--release-key FILE] [--version V --binary OS/ARCH=FILE ...] [--out FILE] MANIFEST
        sign a release at the workstation, with the owner's SSH key (a hardware token asks for a touch) and the release key; no --binary: the manifest only
  hermes release deploy --manifest FILE [--release-key FILE] [--version V --binary OS/ARCH=FILE ...] [--repo DIR] [--source TEXT ...] [--notify LIST]
                        [--haos-platform OS/ARCH] HOST ...
        send a release to the hosts, ask the owner to approve it with a passkey, and install it, the first host alone first (make deploy).
        --notify asks on these channels of the manifest (release.channels) instead of its usual ones, and says there how it ended: email,app or all
  hermes release unpack --host NAME STAGE
        write the installer inside this binary into a stage (a host runs this on a release that was approved)
  hermes release changelog
        what changed up to this version, as Markdown: a Home Assistant OS host shows it with the update (docs/haos.md)
  hermes release courier-key [--host NAME]
        on a host of release.couriers: make the key it passes releases on with, and print the line that lets it in on a Home Assistant OS host (docs/haos.md)
  hermes release receive --host NAME
        on a Home Assistant OS host: what a courier's key runs there; it takes a release only with the owner's approval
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
		var via *string // nil: not given, so the manifest's usual channels
		fs.Func("notify", "the channels to ask the owner on, with commas between them, or all; none: the manifest's release.notify", func(s string) error {
			via = &s
			return nil
		})
		haos := fs.String("haos-platform", "", "the platform of the --binary that Home Assistant OS hosts run")
		if !parse(1, -1) {
			return 2
		}
		if *man == "" {
			fs.Usage()
			return 2
		}
		d, m, err := newDeploy(*man, *relKey, *ver, *haos, bins, fs.Args(), stdout)
		if err != nil {
			return fail(err)
		}
		channels := m.Release.Notify
		if via != nil {
			if d.Notify, err = chosenChannels(*via, m.Release.Channels); err != nil {
				return fail(err)
			}
			channels, d.Carry.Notify = d.Notify, d.Notify
		}
		d.Source = source
		d.Changes = manifestChanges(d.Manifest)
		if *repo != "" {
			d.Commits = func(running []string) []string { return commitsSince(*repo, running) }
		}
		if *dry {
			if len(channels) > 0 {
				fmt.Fprintf(stdout, "deploy: would ask by: %s\n", strings.Join(channels, ", "))
			}
			if len(d.Carry.Hosts) > 0 {
				fmt.Fprintf(stdout, "deploy: %s would get it from %s once every other host runs it\n", strings.Join(d.Carry.Hosts, ", "), strings.Join(d.Couriers, " or "))
			}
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
	case "changelog":
		if !parse(0, 0) {
			return 2
		}
		text, err := base64.StdEncoding.DecodeString(changelog)
		if err != nil {
			return fail(err)
		}
		fmt.Fprint(stdout, string(text))
		return 0
	case "receive":
		host := fs.String("host", "", "this host's name in the manifest")
		if !parse(0, 0) || *host == "" {
			return 2
		}
		rep := receiveRelease(context.Background(), *host, os.Getenv("SSH_ORIGINAL_COMMAND"), os.Stdin)
		if err := json.NewEncoder(stdout).Encode(rep); err != nil {
			return fail(err)
		}
		if rep.Error != "" {
			return 1
		}
		return 0
	case "courier-key":
		host := fs.String("host", "", "this host's name in the manifest (default: by its tailnet address)")
		if !parse(0, 0) {
			return 2
		}
		if err := courierKey(*host, stdout, stderr); err != nil {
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

// chosenChannels reads the channels a deploy names (--notify), of the ones its manifest has.
func chosenChannels(list string, has map[string]string) ([]string, error) {
	if len(has) == 0 {
		return nil, errors.New("--notify: the manifest names no channels to choose from (release.channels, docs/passkey-deploys.md)")
	}
	all := slices.Sorted(maps.Keys(has))
	no := func(why string) error {
		return fmt.Errorf("--notify %s; the manifest's channels are: %s (or %s)", why, strings.Join(all, ", "), manifest.AllChannels)
	}
	var out []string
	for _, c := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if _, ok := has[c]; !ok && c != manifest.AllChannels {
			return nil, no(fmt.Sprintf("names %q, which is not a channel", c))
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	switch {
	case len(out) == 0:
		return nil, no("names no channel")
	case len(out) == 1 && out[0] == manifest.AllChannels:
		return all, nil
	case slices.Contains(out, manifest.AllChannels):
		return nil, no(manifest.AllChannels + " goes with no other name")
	}
	return out, nil
}

// newDeploy checks what can be checked here and works out who is asked. A Home Assistant OS host serves no API: the couriers among the hosts pass the release
// on to it, and without one it is left out. haosPlatform is the binary such a host runs.
func newDeploy(manifestPath, relKey, ver, haosPlatform string, binList, hosts []string, stdout io.Writer) (*release.Deploy, *manifest.Manifest, error) {
	raw, m, err := readManifest(manifestPath)
	if err != nil {
		return nil, nil, err
	}
	if m.Release == nil {
		return nil, nil, errors.New("the manifest has no release section, so no host takes a release this way: use the hardware token (make deploy TOKEN=1, docs/passkey-deploys.md)")
	}
	bins, err := binaries(binList)
	if err != nil {
		return nil, nil, err
	}
	if ver, err = releaseVersion(ver, bins, manifestPath); err != nil {
		return nil, nil, err
	}
	signer, err := trust.LoadReleaseKey(relKey, "")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("no release key at %s (hermes release keygen makes one; docs/passkey-deploys.md)", relKey)
	}
	if err != nil {
		return nil, nil, err
	}
	d := &release.Deploy{Version: ver, Manifest: raw, Binaries: bins, Signer: signer, Site: m.Release.Site, Out: stdout, Client: &http.Client{}}
	target := func(name string) release.Target {
		return release.Target{Name: name, URL: "http://" + net.JoinHostPort(m.Hosts[name].Tailnet, strconv.Itoa(api.DefaultPort))}
	}
	for _, c := range m.Release.Couriers {
		if slices.Contains(hosts, c) && (len(bins) == 0 || bins[haosPlatform] != "") {
			d.Couriers = append(d.Couriers, c)
		}
	}
	if len(bins) > 0 {
		d.Carry.Platform = haosPlatform
	}
	for _, h := range hosts {
		host, ok := m.Hosts[h]
		switch {
		case ok && !host.ServesAPI() && len(d.Couriers) > 0:
			d.Carry.Hosts = append(d.Carry.Hosts, h)
		case !ok:
			return nil, nil, fmt.Errorf("%s is not a host in the manifest", h)
		case !host.ServesAPI():
			d.Skipped = append(d.Skipped, h+": a Home Assistant OS host needs a deploy with the hardware token (make deploy TOKEN=1 HOSTS="+h+", docs/haos.md)")
			fmt.Fprintf(stdout, "deploy: %s\n", d.Skipped[len(d.Skipped)-1])
		default:
			d.Targets = append(d.Targets, target(h))
		}
	}
	d.Whole = true
	for name, h := range m.Hosts {
		d.Whole = d.Whole && (!h.ServesAPI() || slices.Contains(hosts, name))
	}
	if len(d.Targets) == 0 {
		return nil, nil, errors.New("no host is left to deploy to (a Home Assistant OS host alone: make deploy TOKEN=1)")
	}
	for _, h := range m.Release.Hosts {
		d.Pages = append(d.Pages, target(h))
	}
	return d, m, nil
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

// releaseNote sends what the approval page tells the owner: a request at warn, which waits for minutes and is worth nothing later, and how a deploy ended at
// notice. A result that waits to be sent counts as taken: it is still worth reading later.
func releaseNote(send func(context.Context, notify.Message) (notify.Receipt, error), source string) func(context.Context, release.Note) error {
	return func(ctx context.Context, n release.Note) error {
		msg := notify.Message{Source: source, Severity: manifest.SeverityNotice, Route: n.Route, ID: n.ID, Title: n.Title, Body: n.Body, NoDedupe: true}
		request := n.Link != ""
		if request {
			msg.Severity, msg.NoQueue = manifest.SeverityWarn, true
			msg.Link, msg.LinkLabel, msg.Until = n.Link, "Open the approval page", n.Until
		} else {
			msg.NoHold = n.Route != "" // by severity it is a notice like any other, which a maintenance window holds
		}
		rc, err := send(ctx, msg)
		switch {
		case rc.Status == state.NotifyDelivered: // even when the log could not be written: a page host that said no would have the other one send it again
			return nil
		case err != nil:
			return err
		case !request && (rc.Status == state.NotifyQueued || (rc.Status == state.NotifyHeld && !msg.NoHold)):
			return nil
		}
		return fmt.Errorf("%s: %s", rc.Status, rc.Error)
	}
}

// releaseListenHost overrides the approval page's listen host in tests when the manifest's tailnet IP is not on a local interface.
var releaseListenHost string

// startRelease gives the API what a deploy approved with a passkey needs on this host, and serves the approval page where the manifest says so.
func startRelease(ctx context.Context, m *manifest.Manifest, self, manifestPath string, srv *api.Server, notifier *notify.Engine) (func(), error) {
	if m.Release == nil {
		return func() {}, nil
	}
	h := &release.Host{
		Self: self, Version: version, Platform: platform(), Site: m.Release.Site, Root: dataDir(), ManifestPath: manifestPath, KeysPath: defaultOwnerKeys(),
		Start: release.SystemdRun,
	}
	srv.Release = append(srv.Release, h)
	if slices.Contains(m.Release.Couriers, self) {
		ssh := courierSSH(m)
		h.CanCarry = ssh.Ready
		c := &release.Courier{Self: self, Manifest: m, Root: dataDir(), ManifestPath: manifestPath, Health: release.HTTPHealth, Send: ssh.Send}
		if notifier != nil {
			c.Notify = releaseNote(notifier.Send, self+"/release")
		}
		go c.Run(ctx, time.Minute)
	}
	if !slices.Contains(m.Release.Hosts, self) {
		return func() {}, nil
	}
	page := &release.Page{Site: m.Release.Site, KeysPath: defaultOwnerKeys(), Channels: m.Release.Channels, Usual: m.Release.Notify}
	if notifier != nil {
		page.Notify, page.Withdraw = releaseNote(notifier.Send, self+"/release"), notifier.Withdraw
	}
	srv.Release = append(srv.Release, page)
	hs := &http.Server{Handler: page.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second}
	host := m.Hosts[self].Tailnet
	if releaseListenHost != "" {
		host = releaseListenHost
	}
	addr := net.JoinHostPort(host, strconv.Itoa(m.Release.ListenPort()))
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

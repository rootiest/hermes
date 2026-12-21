// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package icons

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// Deploying (docs/rollout/backups-and-icon-deploys.md, M5f; the procedures of rootiest-icons docs/deployments.md): `hermes icons deploy` replaces a service's targets with
// their published upstream file. Each replaced file is backed up first, written by the adapter its verify names, and read back; a run's backup
// folder holds the old files and deploy.json, which is the deployment record.

// Adapters, by a target's verify.
const (
	AdapterFile     = "file"      // a file on the host, written in place
	AdapterBind     = "bind"      // a file in a container, written through its bind mount on the host
	AdapterPocketID = "pocket-id" // a Pocket ID client logo or application image, uploaded through its API
	AdapterRelease  = "release"   // embedded in an image (the hub's): a release of its own, verified only
	AdapterNone     = "none"      // a record target: deployed by hand, then `hermes icons mark`
)

// Plan actions.
const (
	ActionReplace = "replace" // stale (or forced): it would be, or was, replaced
	ActionCurrent = "current" // already the upstream file
	ActionRefused = "refused" // cannot be deployed from here, or now; Reason says why
)

// pocketIDPath is the Pocket ID API path that serves an image: a client's logo or an application image. v2 takes a new one at the same
// path (/api/oidc/clients/<id>/logo, /api/application-images/<kind>); v3 serves them at /api/clients/<id>/logo and
// /api/application-assets/<kind> and takes them under /api/admin (rootiest-infra #350). pocketIDUpload maps one to the other.
var pocketIDPath = regexp.MustCompile(`^/api/((oidc/)?clients/[0-9a-f-]{36}/logo|application-(images|assets)/(logo|favicon|background))$`)

// BindFinder maps a path in a container to the host path behind it (dockeract's Client and Fake).
type BindFinder interface {
	BindSource(ctx context.Context, container, path string) (string, error)
}

// Deployer deploys the icon targets of one service.
type Deployer struct {
	M    *manifest.Manifest
	Self string // this host; "" on the workstation, which deploys only Pocket ID targets
	Home string
	// Read reads what is deployed (for the backup and the read-back), Binds maps container paths, Fetch gets the published files.
	Read  Reader
	Binds BindFinder // nil: container targets are refused
	Fetch *Fetcher
	// ServedBy is the host that serves a failover group now ("" when not known). A file of a group's service is written only where the group
	// is served: one written on a host the group has left would be replaced by the failback.
	ServedBy func(group string) string
	// PocketIDKey is Pocket ID's admin API key (ROOTIEST_ID_API_KEY, on the workstation only: docs/rollout/backups-and-icon-deploys.md, decision 5); "" refuses its targets.
	PocketIDKey string
	BackupDir   string // where each applied run's folder is made
	Now         func() time.Time
}

// Step is one target of a run: what it is, how it would be deployed, and what happened.
type Step struct {
	Source  string `json:"source"`
	Way     string `json:"way"`
	Where   string `json:"where"`
	Adapter string `json:"adapter"`
	Action  string `json:"action"`
	Reason  string `json:"reason,omitempty"` // for a refused step
	Old     string `json:"old_sha256,omitempty"`
	New     string `json:"new_sha256,omitempty"`
	Commit  string `json:"upstream_commit,omitempty"`
	Backup  string `json:"backup,omitempty"` // the old file, relative to the run's folder ("" when there was none)
	Result  string `json:"result,omitempty"` // applied: "ok", or what failed

	target manifest.IconTarget
}

// Run is one deploy of a service: deploy.json in the run's folder.
type Run struct {
	Service string    `json:"service"`
	Host    string    `json:"host"` // where it ran ("workstation" for "")
	At      time.Time `json:"at"`
	Applied bool      `json:"applied"`
	Forced  bool      `json:"forced"`
	Steps   []Step    `json:"steps"`
	Dir     string    `json:"-"` // the run's folder, when one was made
}

func (d *Deployer) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Deploy plans, and with apply carries out, the deploy of service's targets (only the one whose source is target, when given). A stale target is
// replaced; force replaces current ones too. The returned run says what happened to each; err is for a run that could not start, or a step
// that failed (the run is still returned, and recorded when a folder was made).
func (d *Deployer) Deploy(ctx context.Context, service, target string, apply, force bool) (*Run, error) {
	s, ok := d.M.Services[service]
	if !ok {
		return nil, fmt.Errorf("no service %q in the manifest", service)
	}
	run := &Run{Service: service, Host: d.Self, At: d.now().UTC(), Applied: apply, Forced: force}
	if run.Host == "" {
		run.Host = "workstation"
	}
	for _, t := range s.IconTargets {
		if target != "" && t.Source != target {
			continue
		}
		run.Steps = append(run.Steps, d.plan(ctx, service, s, t, force))
	}
	if len(run.Steps) == 0 {
		if target != "" {
			return nil, fmt.Errorf("%s has no icon target with the source %s", service, target)
		}
		return nil, fmt.Errorf("%s has no icon targets", service)
	}
	if !apply || !slices.ContainsFunc(run.Steps, func(st Step) bool { return st.Action == ActionReplace }) {
		return run, nil
	}
	run.Dir = filepath.Join(d.BackupDir, run.At.Format("20060102T150405Z")+"-"+service)
	if err := os.MkdirAll(run.Dir, 0o700); err != nil {
		return run, err
	}
	var failed []string
	for i := range run.Steps {
		st := &run.Steps[i]
		if st.Action != ActionReplace {
			continue
		}
		if err := d.apply(ctx, st, run.Dir); err != nil {
			st.Result = err.Error()
			failed = append(failed, st.Where)
			continue
		}
		st.Result = "ok"
	}
	if err := writeJSON(filepath.Join(run.Dir, "deploy.json"), run); err != nil {
		return run, err
	}
	if len(failed) > 0 {
		return run, fmt.Errorf("%d of the targets failed (%s); the old files are in %s", len(failed), strings.Join(failed, ", "), run.Dir)
	}
	return run, nil
}

// plan classifies one target and compares it with upstream, changing nothing.
func (d *Deployer) plan(ctx context.Context, service string, s manifest.Service, t manifest.IconTarget, force bool) Step {
	st := Step{Source: t.Source, target: t}
	refuse := func(format string, a ...any) Step {
		st.Action, st.Reason = ActionRefused, fmt.Sprintf(format, a...)
		return st
	}
	host := s.IconHost(t)
	switch v := t.Verify; {
	case t.Record:
		st.Way, st.Where, st.Adapter = "record", t.Note, AdapterNone
		return refuse("a record target: deploy it by hand, then hermes icons mark %s --target %s", service, t.Source)
	case v.File != "":
		st.Way, st.Where, st.Adapter = "file", v.File, AdapterFile
	case v.Container != "":
		st.Way, st.Where, st.Adapter = "container", v.Container+":"+v.Path, AdapterBind
	default:
		st.Way, st.Where, st.Adapter = "url", v.URL, AdapterRelease
		if d.pocketID(v.URL) {
			st.Adapter = AdapterPocketID
		}
	}
	switch st.Adapter {
	case AdapterFile, AdapterBind:
		if d.Self != host {
			return refuse("on %s: run hermes icons deploy there", host)
		}
		if g := d.M.Membership(service).Group; g != "" {
			if fg, ok := d.M.FailoverGroups[g]; ok && !fg.Drill {
				served := ""
				if d.ServedBy != nil {
					served = d.ServedBy(g)
				}
				switch {
				case served == "":
					return refuse("where group %s is served is not known here (hermes placement): a file it moves is written only where it is served", g)
				case served != d.Self:
					return refuse("group %s is served by %s: deploy after the failback, or the failback replaces this file", g, served)
				}
			}
		}
		if st.Adapter == AdapterBind && d.Binds == nil {
			return refuse("Docker is not available here")
		}
	case AdapterPocketID:
		if d.PocketIDKey == "" {
			return refuse("Pocket ID's admin key is not set (ROOTIEST_ID_API_KEY, on the workstation)")
		}
	case AdapterRelease:
		return refuse("embedded in the service's image: a release of its own (for the hub, rootiest-hub docs/deploy.md); verified only")
	}
	b, err := d.Fetch.File(ctx, t.Source)
	if err != nil {
		return refuse("the published file: %v", err)
	}
	st.New = Sum(b)
	if old, err := d.Read.Read(ctx, *t.Verify); err == nil {
		st.Old = Sum(old)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return refuse("cannot read what is deployed: %v", err)
	} else if st.Adapter == AdapterFile {
		// a file not there yet is written, but not into a folder that is not there: that is more likely a wrong path
		if fi, err := os.Stat(filepath.Dir(d.abs(t.Verify.File))); err != nil || !fi.IsDir() {
			return refuse("its folder %s does not exist", filepath.Dir(d.abs(t.Verify.File)))
		}
	}
	if st.Old == st.New && !force {
		st.Action = ActionCurrent
		return st
	}
	st.Action = ActionReplace
	return st
}

// pocketID says whether u is a Pocket ID image the API takes: on one of the pocket-id service's hostnames, at an image path.
func (d *Deployer) pocketID(u string) bool {
	pu, err := url.Parse(u)
	if err != nil || pu.Scheme != "https" || !pocketIDPath.MatchString(pu.Path) {
		return false
	}
	s, ok := d.M.Services["pocket-id"]
	return ok && s.Edge != nil && slices.Contains(s.Edge.Hostnames, pu.Hostname())
}

// apply backs up, writes and reads back one planned step.
func (d *Deployer) apply(ctx context.Context, st *Step, dir string) error {
	t := st.target
	b, err := d.Fetch.File(ctx, st.Source)
	if err != nil {
		return fmt.Errorf("the published file: %w", err)
	}
	if Sum(b) != st.New {
		return fmt.Errorf("the published file changed since the plan (%.12s, now %.12s); run again", st.New, Sum(b))
	}
	if c, err := d.Fetch.LastCommit(ctx, st.Source); err == nil {
		st.Commit = c.SHA
	}
	old, err := d.Read.Read(ctx, *t.Verify)
	switch {
	case err == nil:
		st.Backup = backupName(st)
		p := filepath.Join(dir, st.Backup)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, old, 0o600); err != nil {
			return fmt.Errorf("backing up: %w", err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("backing up: cannot read what is deployed: %w", err)
	}
	switch st.Adapter {
	case AdapterFile:
		err = writeFile(d.abs(t.Verify.File), b)
	case AdapterBind:
		var p string
		if p, err = d.Binds.BindSource(ctx, t.Verify.Container, t.Verify.Path); err == nil {
			err = writeFile(p, b)
		}
	case AdapterPocketID:
		err = d.upload(ctx, t.Verify.URL, path.Base(st.Source), b)
	default:
		err = fmt.Errorf("the %s adapter does not write", st.Adapter)
	}
	if err != nil {
		return fmt.Errorf("writing: %w", err)
	}
	got, err := d.Read.Read(ctx, *t.Verify)
	if err != nil {
		return fmt.Errorf("reading it back: %w", err)
	}
	if Sum(got) != st.New {
		return fmt.Errorf("read back %.12s, not the upstream %.12s", Sum(got), st.New)
	}
	return nil
}

func (d *Deployer) abs(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(d.Home, p)
}

// backupName is where a step's old file goes in the run's folder: the file's path, the container and its path, or the URL's host and path.
func backupName(st *Step) string {
	switch st.Adapter {
	case AdapterFile:
		return filepath.Join("file", strings.TrimPrefix(filepath.Clean("/"+st.Where), "/"))
	case AdapterBind:
		c, p, _ := strings.Cut(st.Where, ":")
		return filepath.Join("container", c, strings.TrimPrefix(filepath.Clean(p), "/"))
	}
	u, _ := url.Parse(st.Where)
	name := strings.TrimPrefix(u.Path, "/")
	if u.RawQuery != "" {
		name += "_" + strings.NewReplacer("=", "-", "&", "_").Replace(u.RawQuery)
	}
	return filepath.Join("url", u.Hostname(), name)
}

// writeFile replaces p through a temporary file in its folder, keeping the old file's mode (0644 for a new one), so a reader never sees half.
func writeFile(p string, b []byte) error {
	mode := fs.FileMode(0o644)
	if st, err := os.Stat(p); err == nil {
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", p)
		}
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".hermes-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

// pocketIDUpload is where a new image for the target read at u goes, and how: POST for a client's logo, PUT for an application image.
// A v2 path takes it where it is read; a v3 path takes it under /api/admin.
func pocketIDUpload(u string) (method, target string, err error) {
	pu, err := url.Parse(u)
	if err != nil {
		return "", "", err
	}
	method = http.MethodPut
	if strings.Contains(pu.Path, "/clients/") {
		method = http.MethodPost
	}
	if strings.HasPrefix(pu.Path, "/api/clients/") || strings.HasPrefix(pu.Path, "/api/application-assets/") {
		pu.Path = "/api/admin/" + strings.TrimPrefix(pu.Path, "/api/")
	}
	return method, pu.String(), nil
}

// upload sends a new image to Pocket ID as rid.sh does: multipart "file", to the path pocketIDUpload gives for the target read at u.
func (d *Deployer) upload(ctx context.Context, u, name string, b []byte) error {
	method, target, err := pocketIDUpload(u)
	if err != nil {
		return err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		return err
	}
	if _, err := fw.Write(b); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, target, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-API-KEY", d.PocketIDKey)
	req.Header.Set("User-Agent", "hermes-icons")
	resp, err := d.Read.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s %s", method, target, resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func writeJSON(p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(b, '\n'), 0o600)
}

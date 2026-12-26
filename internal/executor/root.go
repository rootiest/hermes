// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package executor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/jobs"
)

// HelperImage is the image of the throwaway containers that do as root what Hermes, running as its user, cannot (the data of services that write as
// root: Portainer's, Kutt's database folder), as the bash scripts do with alpine. It is in the manifest's tooling_images so that no prune removes it.
const HelperImage = "alpine:3"

// Mount is a host path given to the helper container.
type Mount struct {
	Host, Container string
	ReadOnly        bool
}

// Root runs a shell command as root in a throwaway helper container.
type Root interface {
	Run(ctx context.Context, mounts []Mount, script string) error
}

// HelperPrefix starts the name of every helper container (the catalog takes job-* containers for passing ones).
const HelperPrefix = "job-hermes-"

// DockerRoot is `docker run --rm` of the helper image. Docker lets a container go on when the command that started it dies, so one whose context ends is
// killed: a plan carried on would run its step again beside it. One that a crash of Hermes left goes on, and is waited for by its name (HelperPrefix).
type DockerRoot struct{ Image string }

// killWait is how long a helper container that is no longer wanted has to end.
const killWait = 10 * time.Second

// Run runs script with sh -c.
func (d DockerRoot) Run(ctx context.Context, mounts []Mount, script string) error {
	image := d.Image
	if image == "" {
		image = HelperImage
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := HelperPrefix + hex.EncodeToString(b)
	args := []string{"run", "--rm", "--name", name, "--network", "none"}
	for _, m := range mounts {
		v := m.Host + ":" + m.Container
		if m.ReadOnly {
			v += ":ro"
		}
		args = append(args, "-v", v)
	}
	args = append(args, image, "sh", "-c", script)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Cancel = func() error {
		kctx, cancel := context.WithTimeout(context.Background(), killWait)
		defer cancel()
		if exec.CommandContext(kctx, "docker", "kill", name).Run() == nil {
			return nil // and the command ends with it
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = killWait
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("helper container: %w: %s", err, strings.TrimSpace(lastLines(out.String(), 5)))
	}
	return nil
}

// RestoreData puts back what BackupData archived: each path that is there now (and a database's -wal and -shm) is moved aside to
// <path>.hermes-undone-<stamp>, kept for a person to look at, and the archive is unpacked in its place, owners and modes as they were. It is the undo
// of an update whose new version may have migrated the data forward (docs/rollout/failover.md, "Updating the home"). Safe to run twice: what a run
// moved aside stays there, and a second one replaces the copy the first had (perhaps halfway) restored.
func (s *Steps) RestoreData(paths []string, archive, stamp string) Step {
	return Step{Name: "restore " + strings.Join(paths, ", ") + " from " + archive, Do: func(ctx context.Context) error {
		if len(paths) == 0 {
			return nil
		}
		var list []string
		for _, p := range paths {
			if path.IsAbs(p) || p != path.Clean(p) || strings.HasPrefix(p, "../") || p == ".." {
				return fmt.Errorf("not a clean path under the home directory: %q", p)
			}
			list = append(list, shQuote(p), shQuote(p+"-wal"), shQuote(p+"-shm"))
		}
		if _, err := os.Stat(archive); err != nil {
			return fmt.Errorf("the archive to restore: %w", err)
		}
		script := "set -e; cd /h; test -s /b/" + shQuote(path.Base(archive)) + "; for p in " + strings.Join(list, " ") +
			`; do u="$p.hermes-undone-` + stamp + `"; if [ -e "$u" ]; then rm -rf "$p"; elif [ -e "$p" ]; then mv "$p" "$u"; fi; done; ` +
			"tar xzpf /b/" + shQuote(path.Base(archive))
		return s.Root.Run(ctx, []Mount{{Host: s.Home, Container: "/h"}, {Host: path.Dir(archive), Container: "/b", ReadOnly: true}}, script)
	}}
}

// shQuote quotes s for sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// PauseJob pauses a cron job that reads the data being moved (Atlas's standby-snapshot during a failback of group A), for at most max: a pause
// that is never lifted ends by itself. Undone by lifting it.
func (s *Steps) PauseJob(dataDir, name string, max time.Duration) Step {
	dir := jobs.PauseDir(dataDir)
	return Step{Name: "pause the job " + name,
		Do:   func(context.Context) error { return jobs.Pause(dir, name, time.Now().Add(max)) },
		Undo: func(context.Context) error { return jobs.Resume(dir, name) }}
}

// ResumeJob lifts a job's pause. There is nothing to undo: a plan that fails after it leaves the job running, which is how it was before.
func (s *Steps) ResumeJob(dataDir, name string) Step {
	dir := jobs.PauseDir(dataDir)
	return Step{Name: "resume the job " + name, Do: func(context.Context) error { return jobs.Resume(dir, name) }}
}

// BackupData archives paths (relative to the home directory; a SQLite database's -wal and -shm are taken with it, and a path that is not there is
// skipped) into archive, as root in the helper container, before a failback overwrites them (failback-recv-fwd.sh's before.tgz) or an update
// runs a new version on them. The archive is the Hermes user's, mode 0600. Running it again writes the same archive again. There is nothing to
// undo.
func (s *Steps) BackupData(paths []string, archive string) Step {
	return Step{Name: "back up " + strings.Join(paths, ", ") + " to " + archive, Do: func(ctx context.Context) error {
		if len(paths) == 0 {
			return nil
		}
		for _, p := range paths {
			if path.IsAbs(p) || p != path.Clean(p) || strings.HasPrefix(p, "../") || p == ".." {
				return fmt.Errorf("not a clean path under the home directory: %q", p)
			}
		}
		dir := path.Dir(archive)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		var list []string
		for _, p := range paths {
			list = append(list, shQuote(p), shQuote(p+"-wal"), shQuote(p+"-shm"))
		}
		// the archive is handed to the user Hermes runs as, readable by it alone: tar runs as root, and a root-owned archive could not be removed
		// (hermes #284)
		tmp, final := "/b/"+shQuote(path.Base(archive))+".tmp", "/b/"+shQuote(path.Base(archive))
		script := "set -e; cd /h; set --; for p in " + strings.Join(list, " ") + `; do [ -e "$p" ] && set -- "$@" "$p"; done; ` +
			`[ $# -gt 0 ] || { echo "none of the paths is there" >&2; exit 1; }; ` +
			"tar czf " + tmp + " \"$@\" && chown " + fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()) + " " + tmp + " && chmod 600 " + tmp +
			" && mv -f " + tmp + " " + final
		return s.Root.Run(ctx, []Mount{{Host: s.Home, Container: "/h", ReadOnly: true}, {Host: dir, Container: "/b"}}, script)
	}}
}

// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/composecheck"
	"git.rootiest.dev/rootiest/hermes/internal/executor"
)

const composePermsUsage = `usage: hermes compose perms [--dry-run] [--json] [--manifest F] [--host H] [<path>...]

Hands files, folders and symlinks under ~/docker that another account (the host's secret_readers, the agents user) owns back to the
owner: chowned in place as root in Hermes's helper container, keeping every account's rights, with env files made private (K2). Paths are
relative to ~/docker, or absolute under it (an agents user's ~/docker link is understood); none means all of it. Flags may come before or
after the paths.`

// agentsDockerRE is a path under some account's ~/docker link: /home/agents/docker/x is the owner's ~/docker/x.
var agentsDockerRE = regexp.MustCompile(`^/home/[^/]+/docker(/|$)`)

// runComposePerms is hermes compose perms. Exit 0 when every file is the owner's and every env file it looked at passes K2, 1 when a file was
// skipped or K2 still fails, 2 when it could not run.
func runComposePerms(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("compose perms", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, composePermsUsage); fs.PrintDefaults() }
	manifestPath := fs.String("manifest", "", "manifest file (default: ~/.config/hermes/manifest.yaml, then /etc/hermes/manifest.yaml)")
	host := fs.String("host", "", "this host's name in the manifest (default: found from the tailnet address)")
	dry := fs.Bool("dry-run", false, "change nothing; list what would change")
	asJSON := fs.Bool("json", false, "print JSON")
	args2, err := parseInterspersed(fs, args)
	if err != nil {
		return 2
	}
	uid := os.Getuid()
	if uid == 0 {
		fmt.Fprintln(stderr, "hermes: compose perms runs as the owner, not root (files would be taken back to root)")
		return 2
	}
	// The home from the account database, not $HOME: this runs for the agents user through sudo, and must not be pointed elsewhere.
	me, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", err)
		return 2
	}
	root := filepath.Join(me.HomeDir, "docker")
	m, self, code := loadManifestAndSelf(*manifestPath, *host, stderr)
	if code != 0 {
		return 2
	}
	h := m.Hosts[self]
	readers := map[uint32]string{}
	for _, n := range h.SecretReaders {
		u, err := user.Lookup(n)
		if err != nil {
			continue // not an account on this host: nothing of theirs to take back
		}
		if id, err := strconv.ParseUint(u.Uid, 10, 32); err == nil && int(id) != uid {
			readers[uint32(id)] = n
		}
	}
	var rels []string
	for _, a := range args2 {
		rel, err := stacksRel(root, a)
		if err != nil {
			fmt.Fprintf(stderr, "hermes: %v\n", err)
			return 2
		}
		rels = append(rels, rel)
	}
	chown := func(rels []string) error {
		// As root in the helper container, ~/docker at /w: chown -h never follows a symlink, and one inside the tree cannot reach past the
		// container's own files.
		for len(rels) > 0 {
			n := min(len(rels), 200)
			q := make([]string, n)
			for i, r := range rels[:n] {
				q[i] = shQuote("/w/" + r)
			}
			script := fmt.Sprintf("chown -h %d:%d -- %s", uid, os.Getgid(), strings.Join(q, " "))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			err := executor.DockerRoot{}.Run(ctx, []executor.Mount{{Host: root, Container: "/w"}}, script)
			cancel()
			if err != nil {
				return err
			}
			rels = rels[n:]
		}
		return nil
	}
	changes, ferr := composecheck.FixPerms(composecheck.PermsOptions{Root: root, Paths: rels, Owner: uint32(uid), Readers: readers, Chown: chown, DryRun: *dry})

	// What K2 still says about the projects looked at, once the files are fixed.
	var k2 []composecheck.Finding
	if !*dry {
		var dirs []string
		for _, c := range changes {
			p := strings.SplitN(c.Path, "/", 2)[0]
			if d := filepath.Join(root, p); (strings.Contains(c.Path, "/") || c.Kind == "dir") && !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
		if len(dirs) > 0 {
			fs2, err := composecheck.Check(composecheck.Options{Home: me.HomeDir, Host: self, Manifest: m, Dirs: dirs})
			if err != nil {
				fmt.Fprintf(stderr, "hermes: the check after the fix: %v\n", err)
			}
			for _, f := range fs2 {
				if f.Rule == "K2" {
					k2 = append(k2, f)
				}
			}
		}
	}

	if *asJSON {
		out := struct {
			Changes []composecheck.PermsChange `json:"changes"`
			K2      []composecheck.Finding     `json:"k2"`
			DryRun  bool                       `json:"dry_run"`
		}{changes, k2, *dry}
		if out.Changes == nil {
			out.Changes = []composecheck.PermsChange{}
		}
		if out.K2 == nil {
			out.K2 = []composecheck.Finding{}
		}
		if code := printJSON(stdout, stderr, out); code != 0 {
			return code
		}
	} else {
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		for _, c := range changes {
			action := c.Action
			if *dry && c.Action != "skipped" {
				action = "would be " + action
			}
			switch c.Action {
			case "skipped":
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", action, c.Kind, c.Path, c.OldMode, c.Reason)
			case "reowned":
				modes := c.OldMode + " -> " + c.NewMode
				if c.Kind == "symlink" {
					modes = ""
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\tfrom %s\n", action, c.Kind, c.Path, modes, c.From)
			default:
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s -> %s\t\n", action, c.Kind, c.Path, c.OldMode, c.NewMode)
			}
		}
		tw.Flush()
		if len(changes) == 0 {
			fmt.Fprintln(stdout, "nothing to fix")
		}
		for _, f := range k2 {
			fmt.Fprintf(stdout, "K2 still fails: %s %s\n", f.Project, f.Detail)
		}
	}
	if ferr != nil {
		fmt.Fprintf(stderr, "hermes: %v\n", ferr)
		return 1
	}
	if len(k2) > 0 || slices.ContainsFunc(changes, func(c composecheck.PermsChange) bool { return c.Action == "skipped" }) {
		return 1
	}
	return 0
}

// stacksRel turns a path argument into one relative to the stacks folder root: relative paths already are, absolute ones must be under root,
// or under another account's ~/docker link (the agents user's), which stands for root.
func stacksRel(root, a string) (string, error) {
	if !filepath.IsAbs(a) {
		rel := path.Clean(filepath.ToSlash(a))
		if rel == ".." || strings.HasPrefix(rel, "../") {
			return "", fmt.Errorf("%s is outside ~/docker", a)
		}
		return rel, nil
	}
	a = filepath.Clean(a)
	if a == root {
		return ".", nil
	}
	if r, ok := strings.CutPrefix(a, root+"/"); ok {
		return r, nil
	}
	if loc := agentsDockerRE.FindStringIndex(a); loc != nil {
		return path.Clean("./" + a[loc[1]:]), nil
	}
	return "", fmt.Errorf("%s is not under %s", a, root)
}

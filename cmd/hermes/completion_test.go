// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The completion table and `hermes help` name the same commands.
func TestCompletionCommandsMatchHelp(t *testing.T) {
	var b bytes.Buffer
	usage(&b)
	inHelp := map[string]bool{}
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") {
			inHelp[strings.Fields(l)[0]] = true
		}
	}
	inTable := map[string]bool{}
	for _, c := range completionCommands {
		inTable[c.name] = true
		if !inHelp[c.name] {
			t.Errorf("%s is completed but `hermes help` does not list it", c.name)
		}
	}
	for n := range inHelp {
		if !inTable[n] {
			t.Errorf("`hermes help` lists %s but the completions leave it out", n)
		}
	}
}

// Every command and subcommand given -h prints its usage and does nothing else, in a home with no manifest, state or keys: the completions run
// each one's -h to read its flags.
func TestEveryCommandsHelpDoesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"HERMES_MANIFEST", "HERMES_SIGN_KEY", "HERMES_GITEA_TOKEN", "HERMES_CF_DNS_TOKEN", "HERMES_INFRA"} {
		t.Setenv(k, "")
	}
	for _, c := range completionCommands {
		if c.name == "version" {
			continue
		}
		paths := [][]string{{c.name}}
		for _, s := range c.subs {
			paths = append(paths, []string{c.name, s})
		}
		for _, p := range paths {
			for _, h := range []string{"-h", "--help"} {
				var out bytes.Buffer
				code := run(append(append([]string{}, p...), h), &out, &out)
				name := strings.Join(p, " ") + " " + h
				if code != 0 && code != 2 {
					t.Errorf("%s: exit %d (want 0 or 2): %s", name, code, firstLine(out.String()))
				}
				if !strings.Contains(strings.ToLower(out.String()), "usage") {
					t.Errorf("%s: no usage in its output: %s", name, firstLine(out.String()))
				}
			}
		}
	}
	var left []string
	filepath.Walk(home, func(p string, fi os.FileInfo, err error) error {
		if err == nil && p != home {
			left = append(left, p)
		}
		return nil
	})
	if len(left) > 0 {
		t.Errorf("-h made files: %v", left)
	}
}

func TestFishCompletions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var out, errb bytes.Buffer
	if code := run([]string{"completion", "fish"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	got := out.String()
	for _, c := range completionCommands {
		if !strings.Contains(got, "-n '__hermes_is' -a "+c.name+" ") {
			t.Errorf("no completion for the command %s", c.name)
		}
		for _, s := range c.subs {
			if !strings.Contains(got, "-n '__hermes_is "+c.name+"' -a "+s) {
				t.Errorf("no completion for %s %s", c.name, s)
			}
		}
	}
	for _, want := range []string{
		"-n '__hermes_under drift' -l manifest -r -F", // a Go flag with a file value
		"-n '__hermes_under placement' -l json",       // from a hand-written usage line
		"-n '__hermes_under failover takeover' -l ",   // a subcommand's flags
		"-n '__hermes_under job run' -l state -r -F",  // read before the "--"
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(got, "(default ") || strings.Contains(got, os.Getenv("HOME")) {
		t.Errorf("the completions carry this machine's defaults or paths")
	}
	if _, err := exec.LookPath("fish"); err == nil {
		f := filepath.Join(t.TempDir(), "hermes.fish")
		os.WriteFile(f, out.Bytes(), 0o644)
		if b, err := exec.Command("fish", "--no-execute", f).CombinedOutput(); err != nil {
			t.Errorf("fish -n: %v: %s", err, b)
		}
	}
}

// fish offers this host's tasks after `tasks run`, and completes `task` as it does `tasks`.
func TestFishCompletesTasks(t *testing.T) {
	fish, err := exec.LookPath("fish")
	if err != nil {
		t.Skip("no fish")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	var out bytes.Buffer
	run([]string{"completion", "fish"}, &out, &out)
	f := filepath.Join(home, "completions.fish")
	os.WriteFile(f, out.Bytes(), 0o644)
	stub := "#!/bin/sh\n[ \"$*\" = 'tasks list' ] || exit 1\n" +
		"printf 'KILL SWITCH ON (x): tasks only plan\\n\\nTASK    MODE\\nprune   on\\nupdate  on\\n'\n"
	os.WriteFile(filepath.Join(home, "hermes"), []byte(stub), 0o755)
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	for line, want := range map[string]string{
		"hermes tasks run ":  "prune update",
		"hermes task run p":  "prune",
		"hermes task r":      "run",
		"hermes tasks show ": "",
	} {
		b, err := exec.Command(fish, "--no-config", "-c", "source "+f+"; complete -C '"+line+"'").CombinedOutput()
		var got []string
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			name, _, _ := strings.Cut(l, "\t")
			got = append(got, name)
		}
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("%q: got %q, want %q (%v)", line, got, want, err)
		}
	}
}

func TestTaskIsTasks(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"task", "-h"}, &out, &out); code != 0 || out.String() != tasksUsage {
		t.Errorf("hermes task -h: exit %d, %q", code, out.String())
	}
}

func TestCompletionRefusesOtherShells(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"completion", "zsh"}, &out, &out); code != 2 || !strings.Contains(out.String(), "completion fish") {
		t.Errorf("zsh: exit %d, %q", code, out.String())
	}
}

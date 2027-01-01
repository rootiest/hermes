// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

// compCmd is one command for shell completion: its subcommands and a short description. The flags are not listed here: they are read from each
// command's own -h when the completions are written, so a new flag needs no change in this file.
type compCmd struct {
	name string
	desc string
	subs []string
}

// completionCommands is every command `hermes` dispatches on (main.go), with the subcommands each one dispatches on. A test checks it against
// the commands `hermes help` lists.
var completionCommands = []compCmd{
	{"version", "print the version", nil},
	{"run", "serve this host's catalog and the fleet view (the daemon)", nil},
	{"catalog", "what runs on this host now", nil},
	{"drift", "differences between the manifest and what runs", nil},
	{"probe", "the heartbeat pages Hermes would serve, and the connectivity probe", []string{"show", "net"}},
	{"icons", "icons deployed on this host against rootiest-icons", []string{"check", "status", "refresh", "mark", "deploy"}},
	{"manifest", "check, list, sign or verify a manifest", []string{"check", "hosts", "sign", "verify"}},
	{"tasks", "the maintenance tasks on this host", []string{"list", "plan", "run", "history", "show"}},
	{"issues", "the issues the weekly digest shows, and their tags", []string{"fixed", "ignore", "broken"}},
	{"replicate", "checked copies of SQLite databases", []string{"snapshot", "digest", "compare", "manifest", "trees", "sync", "report"}},
	{"job", "run a cron job and record that it ran", []string{"run", "list"}},
	{"notify", "send a notification, check the notifiers, read the log", []string{"check", "log"}},
	{"devices", "the smart home devices watched on this host, and when they went offline and came back", []string{"open", "close", "windows"}},
	{"maintenance", "hold notifications below critical during planned work", []string{"on", "done", "off", "status", "active", "cancel", "history"}},
	{"status", "messages on the status page's Recent events list", []string{"post", "list", "delete", "sync"}},
	{"failover", "the failover groups: status, decisions, drills, holds", []string{"check", "report", "install-root", "plan", "ask", "check-standby", "archives", "takeover", "drill", "fence", "self-fence", "move", "plans", "resolve", "hold", "release", "status", "events"}},
	{"placement", "who serves each failover group", nil},
	{"backup", "what this host's restic job covers", []string{"job"}},
	{"keys", "this host's identity key", []string{"init", "show"}},
	{"release", "sign a release, or deploy one approved with a passkey", []string{"keygen", "keys", "sign", "deploy", "unpack", "changelog", "courier-key", "receive"}},
	{"update", "update this host's services, or a group's on the standby and the home", []string{"all", "services"}},
	{"dns", "the public names' DNS records against the manifest", []string{"plan", "live", "apply"}},
	{"docs", "write the estate's reference files from the fleet view", nil},
	{"compose", "this host's Compose projects against the compose standard", []string{"check", "trim", "perms"}},
	{"completion", "print shell completions (fish)", []string{"fish"}},
	{"help", "print the help", nil},
}

func runCompletion(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprint(stdout, completionUsage)
		return 0
	}
	if len(args) != 1 || args[0] != "fish" {
		fmt.Fprint(stderr, completionUsage)
		return 2
	}
	writeFishCompletions(stdout)
	return 0
}

const completionUsage = `Usage: hermes completion fish

Prints fish completions for hermes: its commands, their subcommands and their flags, read from each command's own -h when this runs.
Write them where fish looks, and again after updating hermes:

  hermes completion fish > ~/.config/fish/completions/hermes.fish
`

// compFlag is one flag of a command: its name without dashes, whether it takes a value, and what it does.
type compFlag struct {
	name  string
	value bool
	desc  string
}

var (
	// Go's flag package prints "  -name type" (or "  -name" for a bool) and the description on the next lines.
	goFlagRE = regexp.MustCompile(`^  -([A-Za-z0-9][A-Za-z0-9-]*)(?:\s+(\S+))?$`)
	// Hand-written usage lines name their flags "--name" or "-name".
	defaultRE   = regexp.MustCompile(`\s*\(default .*\)\s*$`)
	usageFlagRE = regexp.MustCompile(`(?:^|[\s\[|(])--?([a-z][a-z0-9-]+)(\s+[A-Za-z<]\S*)?`)
)

// commandFlags runs `hermes <path...> -h` in this process and reads the flags from what it prints. Every command prints its help without
// doing anything (TestEveryCommandsHelpDoesNothing), so this is safe to run anywhere.
func commandFlags(path []string) []compFlag {
	var out bytes.Buffer
	run(append(append([]string{}, path...), "-h"), &out, &out)
	lines := strings.Split(out.String(), "\n")
	seen := map[string]bool{}
	var flags []compFlag
	for i, l := range lines {
		m := goFlagRE.FindStringSubmatch(l)
		if m == nil || seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		f := compFlag{name: m[1], value: m[2] != ""}
		if i+1 < len(lines) {
			// without Go's "(default ...)": it is this machine's value, often a path under its home
			f.desc = strings.TrimSpace(defaultRE.ReplaceAllString(lines[i+1], ""))
		}
		flags = append(flags, f)
	}
	if len(flags) > 0 {
		return flags
	}
	// No Go flag list: a hand-written usage line, e.g. "Usage: hermes placement [--json] [--manifest file]".
	for _, l := range lines {
		if !strings.Contains(strings.ToLower(l), "usage") {
			continue
		}
		for _, m := range usageFlagRE.FindAllStringSubmatch(l, -1) {
			if seen[m[1]] || m[1] == "h" || m[1] == "help" {
				continue
			}
			seen[m[1]] = true
			flags = append(flags, compFlag{name: m[1], value: m[2] != ""})
		}
	}
	return flags
}

// helpDescriptions maps "cmd sub" to the description `hermes help` gives it, for subcommands it lists ("icons status|refresh" gives both).
func helpDescriptions() map[string]string {
	var b bytes.Buffer
	usage(&b)
	out := map[string]string{}
	for _, l := range strings.Split(b.String(), "\n") {
		if !strings.HasPrefix(l, "  ") {
			continue
		}
		left, desc, ok := strings.Cut(strings.TrimSpace(l), "  ")
		if !ok {
			continue
		}
		f := strings.Fields(left)
		if len(f) < 2 {
			continue
		}
		for _, sub := range strings.Split(strings.Trim(f[1], "[]"), "|") {
			sub = strings.TrimSpace(sub)
			if k := f[0] + " " + sub; out[k] == "" {
				out[k] = strings.TrimSpace(desc)
			}
		}
	}
	return out
}

// fileFlag is true for a flag whose value is a path, so fish offers files for it.
func fileFlag(name string) bool {
	for _, w := range []string{"manifest", "file", "out", "state", "dir", "checkout", "key", "sig", "current", "files", "backup-dir", "release-key", "repo"} {
		if name == w {
			return true
		}
	}
	return false
}

func fishQuote(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

func writeFishCompletions(w io.Writer) {
	fmt.Fprint(w, `# fish completions for hermes, written by `+"`hermes completion fish`"+` (`+"hermes "+version+`).
# Write them again after updating hermes: hermes completion fish > ~/.config/fish/completions/hermes.fish

# the words typed after "hermes", without the options ("task" is another name for "tasks")
function __hermes_words
    set -l t (commandline -opc)
    set -e t[1]
    test "$t[1]" = task; and set t[1] tasks
    for w in $t
        string match -q -- '-*' $w; or echo $w
    end
end

# __hermes_is A B: exactly the words A B were typed (an empty list: no word yet)
function __hermes_is
    set -l w (__hermes_words)
    test (count $w) -eq (count $argv); or return 1
    for i in (seq (count $argv))
        test "$w[$i]" = "$argv[$i]"; or return 1
    end
end

# __hermes_under A B: the typed words start with A B
function __hermes_under
    set -l w (__hermes_words)
    test (count $w) -ge (count $argv); or return 1
    for i in (seq (count $argv))
        test "$w[$i]" = "$argv[$i]"; or return 1
    end
end

# the names of this host's maintenance tasks (the rows of the list; its other lines start with a capital)
function __hermes_tasks
    command hermes tasks list 2>/dev/null | string match -rg '^([a-z][a-z0-9-]*)\s'
end

complete -c hermes -f
`)
	descs := helpDescriptions()
	for _, c := range completionCommands {
		fmt.Fprintf(w, "\n# %s\n", c.name)
		fmt.Fprintf(w, "complete -c hermes -n '__hermes_is' -a %s -d %s\n", c.name, fishQuote(c.desc))
		paths := [][]string{{c.name}}
		for _, s := range c.subs {
			d := descs[c.name+" "+s]
			if d == "" {
				fmt.Fprintf(w, "complete -c hermes -n '__hermes_is %s' -a %s\n", c.name, s)
			} else {
				fmt.Fprintf(w, "complete -c hermes -n '__hermes_is %s' -a %s -d %s\n", c.name, s, fishQuote(d))
			}
			paths = append(paths, []string{c.name, s})
		}
		if c.name == "version" || c.name == "help" || c.name == "completion" {
			continue
		}
		for _, p := range paths {
			flags := commandFlags(p)
			sort.Slice(flags, func(i, j int) bool { return flags[i].name < flags[j].name })
			for _, f := range flags {
				opt := "-l " + f.name // Go's flags take -name and --name alike
				if len(f.name) == 1 {
					opt = "-o " + f.name
				}
				extra := ""
				switch {
				case f.value && fileFlag(f.name):
					extra = " -r -F"
				case f.value:
					extra = " -r"
				}
				d := ""
				if f.desc != "" {
					d = " -d " + fishQuote(f.desc)
				}
				fmt.Fprintf(w, "complete -c hermes -n '__hermes_under %s' %s%s%s\n", strings.Join(p, " "), opt, extra, d)
			}
		}
	}
	fmt.Fprint(w, `
# arguments that are tasks
complete -c hermes -n '__hermes_is tasks plan; or __hermes_is tasks run; or __hermes_is tasks history' -a '(__hermes_tasks)'
`)
	// arguments that are files
	fmt.Fprint(w, `
# arguments that are files
complete -c hermes -n '__hermes_under manifest check; or __hermes_under manifest hosts; or __hermes_under manifest sign; or __hermes_under manifest verify' -F
complete -c hermes -n '__hermes_under compose check; or __hermes_under icons check' -F
`)
}

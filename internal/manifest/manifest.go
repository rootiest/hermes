// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package manifest is the declared intent for the estate: the hosts, their roles, and the services with their home,
// fallbacks, data and health checks. It is kept in git (rootiest-infra), validated in CI, and pushed to every host with the
// binary. What actually runs is the catalog's business; the difference between the two is the drift report.
package manifest

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

// Version is the schema version this build understands.
const Version = 1

// Roles a host can have.
const (
	RoleWorker     = "worker"     // runs services, can be a home or a fallback
	RoleWitness    = "witness"    // the default decider of the groups it is not home to; also an edge fallback and may run light services
	RoleStandalone = "standalone" // observed and monitored, never failed over
)

// Ranges of a service's update field (imagever's, which the planner reads).
const (
	UpdatePatch = "patch"
	UpdateMinor = "minor"
	UpdateNone  = "none"
)

// Kinds of data, and how a standby copy of each is kept (docs/design.md, section 7.2).
const (
	KindSQLite   = "sqlite"
	KindBoltDB   = "boltdb"
	KindPostgres = "postgres"
	KindCouchDB  = "couchdb"
	KindFiles    = "files"
	KindNone     = "none"
)

// Manifest is the whole file.
type Manifest struct {
	Version  int                `yaml:"version"`
	Hosts    map[string]Host    `yaml:"hosts"`
	Devices  map[string]Device  `yaml:"devices,omitempty"`
	Access   *Access            `yaml:"access,omitempty"`
	Services map[string]Service `yaml:"services"`
	// FailoverGroups are the units that fail over and back together (docs/rollout/failover.md); a service joins one with Service.Failover.
	FailoverGroups map[string]FailoverGroup `yaml:"failover_groups,omitempty"`
	// Cloudflare is the account whose load balancer pools the failover checks read (docs/rollout/failover.md, M4c).
	Cloudflare *Cloudflare `yaml:"cloudflare,omitempty"`
	// DNS is how Hermes points the public names at the hosts itself (docs/flip.md), in place of Cloudflare's load balancers.
	DNS *DNS `yaml:"dns,omitempty"`
	// Notifiers are the ways to reach the owner (addresses and secret names only) and Notifications the routing and limits over them: the notification
	// function of docs/notify.md.
	Notifiers     map[string]Notifier `yaml:"notifiers,omitempty"`
	Notifications *Notifications      `yaml:"notifications,omitempty"`
	// StatusPage is where the status page runs, for posting on its Recent events list (docs/status-messages.md).
	StatusPage *StatusPage `yaml:"status_page,omitempty"`
	// Release is how a deploy is approved with a passkey, from a phone (docs/passkey-deploys.md).
	Release *Release `yaml:"release,omitempty"`
	// NetProbe is the connectivity probe: which hosts measure their public IP and their latency to a few anchors, and where they publish it
	// (docs/netprobe.md).
	NetProbe *NetProbe `yaml:"netprobe,omitempty"`
	// ProviderNotices is where the hosting providers announce maintenance, and which hosts watch it (docs/provider-notices.md).
	ProviderNotices *ProviderNotices `yaml:"provider_notices,omitempty"`
	// ToolingImages are images that no container or compose file names but that must never be removed (the restic, standby and failback helpers):
	// each is a repository (restic-backup, which protects every tag) or repository:tag, either with path.Match wildcards. See docs/tasks.md.
	ToolingImages []string `yaml:"tooling_images,omitempty"`
	// DeployOrder is the order a deploy takes the hosts in; the first is the canary. Hosts it leaves out come after the listed ones, by name, and
	// a deploy warns about each. Empty, every host is taken by name.
	DeployOrder []string `yaml:"deploy_order,omitempty"`
}

// Access says how the API identifies callers through Tailscale (docs/design.md, section 5.4). Without it the API admits only the
// addresses of the hosts and devices in this manifest. With it, the caller's identity comes from tailscaled's whois and the check fails
// closed: a host is a node carrying Tag whose address is a manifest host's, a device is any untagged node owned by Owner.
type Access struct {
	Tag   string `yaml:"tag"`   // the ACL tag every host carries (tag:hermes)
	Owner string `yaml:"owner"` // the login that owns the devices allowed to read the API
	// DeviceTags are ACL tags whose nodes may read the API as devices, like the owner's own: a machine of the owner's that is tagged (Talos, under
	// tag:server) belongs to the tag and not to the owner any more.
	DeviceTags []string `yaml:"device_tags,omitempty"`
}

// Device is one of the owner's own machines (a workstation, a phone): allowed to read the Hermes API, never a host.
type Device struct {
	Nickname string `yaml:"nickname,omitempty"`
	Tailnet  string `yaml:"tailnet"`
}

// Host is one machine.
type Host struct {
	Nickname string `yaml:"nickname,omitempty"` // display name (Atlas, Heracles, ...)
	Tailnet  string `yaml:"tailnet"`            // tailnet address Hermes and the API bind to
	// Keys are the public halves of the host's Hermes identity keys ("ed25519:<base64>", docs/security.md). A host with keys must sign what it asks another
	// host to do; two are listed while one is being rotated.
	Keys   []string `yaml:"keys,omitempty"`
	Public string   `yaml:"public,omitempty"` // public address, if any
	SSH    []string `yaml:"ssh,omitempty"`    // SSH config aliases
	// Provider is who hosts this server and where, for the provider's maintenance notices (docs/provider-notices.md); unset: nobody's, or not watched.
	Provider *HostProvider `yaml:"provider,omitempty"`
	Role     string        `yaml:"role"`
	// Platform is where this host's Hermes runs: unset for a systemd user service beside Docker, haos for a Home Assistant OS add-on (docs/haos.md).
	Platform string `yaml:"platform,omitempty"`
	Edge     bool   `yaml:"edge,omitempty"` // serves public traffic (Caddy) and can be flipped
	RAMMB    int    `yaml:"ram_mb,omitempty"`
	// Heartbeat compatibility (docs/rollout/heartbeat.md): the pages the status page reads, served on the tailnet address.
	HeartbeatPort  int              `yaml:"heartbeat_port,omitempty"`  // 0 = not served; 8098 beside the old heartbeat, 8099 after cutover
	PromotedMarker string           `yaml:"promoted_marker,omitempty"` // a file whose existence means this host is serving its standby copies (until the controller exists)
	Units          []string         `yaml:"units,omitempty"`           // systemd units that must be active
	Backups        []Backup         `yaml:"backups,omitempty"`         // backup reports this host publishes at /backup/<id>.json for the status page
	Checks         map[string]Check `yaml:"checks,omitempty"`          // component checks for things with no hostname of their own, served at /checks (Hestia's Home Assistant stack)
	Maintenance    *Maintenance     `yaml:"maintenance,omitempty"`     // scheduled upkeep tasks (docs/rollout/tasks-and-icons.md): what each does is documented in docs/tasks.md
	Jobs           map[string]Job   `yaml:"jobs,omitempty"`            // cron jobs that stay bash, watched by Hermes (docs/rollout/tasks-and-icons.md, M2d)
	Notify         *Notify          `yaml:"notify,omitempty"`          // where this host finds its notification credentials (and, as a stopgap, the witness's ntfy_env for the icon digest)
	// MaintenancePages is the folder of this host's Caddy maintenance switch (a file named after a site's `import errors <name>` puts up its
	// maintenance page; relative to the home directory). An update of a service here puts the service's page up while it is recreated
	// (docs/rollout/failover.md, "Updating the home"); unset, it puts up none.
	MaintenancePages string `yaml:"maintenance_pages,omitempty"`
	// BackupReports is the folder where this host's restic job writes its reports (relative to the home directory). On a backup of a failover
	// group it also publishes the group's moving backups from there, as the job writes them while it serves the group (docs/rollout/backups-and-icon-deploys.md, M5d).
	BackupReports string `yaml:"backup_reports,omitempty"`
	// BackupJob is what this host's restic job (deploy/restic) backs up; with it, each of the host's backups says its paths and dumps. The
	// job is given both on each run by `hermes backup job --files` (docs/rollout/backups-and-icon-deploys.md, M5e).
	BackupJob *BackupJob `yaml:"backup_job,omitempty"`
	// SupportDirs are the entries of ~/docker that are not Compose projects (restic, failover, ntfy.env): the compose standard's rule C3.
	SupportDirs []string `yaml:"support_dirs,omitempty"`
	// SecretReaders are the accounts besides a file's owner that may read env files through an ACL (agents): the compose standard's rule K2.
	SecretReaders []string `yaml:"secret_readers,omitempty"`
	// ComposeExceptions excuse this host from host-wide rules of the compose standard (H1), or every project on it from one, each with a reason.
	ComposeExceptions []ComposeException `yaml:"compose_exceptions,omitempty"`
	// RequireSignedReads makes this host's Hermes refuse a read of a replica or of a lent copy that the asking host did not sign (docs/security.md). Off, it
	// serves them and logs the ones that are not signed.
	RequireSignedReads bool `yaml:"require_signed_reads,omitempty"`
}

// BackupJob is the restic job's own part: the directories it backs up (each also mounted into its container at its own path) and the restic
// exclude patterns, written as restic reads them (an absolute pattern for one directory, a bare name for every match).
type BackupJob struct {
	Paths    []JobPath `yaml:"paths"`
	Excludes []string  `yaml:"excludes,omitempty"`
}

// JobPath is a directory the job backs up: relative to the home directory, or absolute. RO mounts it read-only (the job then cannot copy a
// SQLite database there, which needs to take its lock). Written as a plain path, or as {path, ro}.
type JobPath struct {
	Path string `yaml:"path"`
	RO   bool   `yaml:"ro,omitempty"`
}

// UnmarshalYAML reads a plain path, or {path, ro}.
func (p *JobPath) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*p = JobPath{}
		return n.Decode(&p.Path)
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("backup_job.paths entry must be a path or {path, ro}")
	}
	*p = JobPath{}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		var key string
		if err := n.Content[i].Decode(&key); err != nil {
			return err
		}
		if seen[key] {
			return fmt.Errorf("duplicate key %q in backup_job.paths", key)
		}
		seen[key] = true
		switch key {
		case "path":
			if err := n.Content[i+1].Decode(&p.Path); err != nil {
				return err
			}
		case "ro":
			if err := n.Content[i+1].Decode(&p.RO); err != nil {
				return err
			}
		default:
			return fmt.Errorf("field %s not found in type manifest.JobPath", key)
		}
	}
	return nil
}

// UpdateRange is a service's update range: one for all its compose services (`update: patch`), or one per compose service with a default for
// the rest (`update: {default: patch, postgres: minor}`), so that a database whose minor releases are fixes only (Postgres) can take them while
// its app keeps to patch releases. A compose service that is not named, with no default, has no range. The map form may also say what the update
// archives before it recreates the service (Archive), which is not a compose service's name.
type UpdateRange struct {
	Default   string
	ByCompose map[string]string
	// Archive, when set, is all the update archives of the service's own data before it stops it (relative to the home directory), and so all a
	// rollback restores, instead of its data entries (`update: {default: minor, archive: [docker/gitea/data/gitea/gitea.db,
	// docker/gitea/data/gitea/conf]}`): for a service whose data folder is large and mostly left alone by a new version (Gitea's repositories),
	// where archiving it whole keeps the service down for minutes. A database in its compose project is still archived with it (hermes #349).
	Archive []string
	// NoArchive is the read-write data an update leaves without a copy on purpose (`no_archive: [docker/searxng/cache]`): folders relative to the
	// home directory, other paths absolute, or Docker volumes by name. Without it the plan says that a rollback could not put them back.
	NoArchive []string
}

// UpdateArchiveKey and UpdateNoArchiveKey are the keys of the update map that hold Archive and NoArchive.
const (
	UpdateArchiveKey   = "archive"
	UpdateNoArchiveKey = "no_archive"
)

// UnmarshalYAML reads a plain range, or a map of compose services (and default) to ranges, with the archive list under UpdateArchiveKey.
func (u *UpdateRange) UnmarshalYAML(n *yaml.Node) error {
	*u = UpdateRange{}
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&u.Default)
	}
	var m map[string]yaml.Node
	if err := n.Decode(&m); err != nil {
		return fmt.Errorf("update is a range (patch, minor, none) or a map of compose services to ranges: %w", err)
	}
	for k, v := range m {
		if k == UpdateArchiveKey {
			if err := v.Decode(&u.Archive); err != nil {
				return fmt.Errorf("update.%s is a list of paths under the home directory: %w", UpdateArchiveKey, err)
			}
			if u.Archive == nil {
				u.Archive = []string{}
			}
			continue
		}
		if k == UpdateNoArchiveKey {
			if err := v.Decode(&u.NoArchive); err != nil {
				return fmt.Errorf("update.%s is a list of folders and Docker volumes: %w", UpdateNoArchiveKey, err)
			}
			continue
		}
		var r string
		if v.Kind != yaml.ScalarNode {
			return fmt.Errorf("update is a range (patch, minor, none) or a map of compose services to ranges: update.%s is not a range", k)
		}
		if err := v.Decode(&r); err != nil {
			return fmt.Errorf("update is a range (patch, minor, none) or a map of compose services to ranges: %w", err)
		}
		if k == "default" {
			u.Default = r
			continue
		}
		if u.ByCompose == nil {
			u.ByCompose = map[string]string{}
		}
		u.ByCompose[k] = r
	}
	return nil
}

// Upstream is a service's upstream repository: one for the compose service with the service's own name or any other that is not named
// (`upstream: github.com/thedevs-network/kutt`), or a map of compose services to repositories (`upstream: {mattermost: github.com/mattermost/mattermost}`),
// whose default is the repository of the others.
type Upstream map[string]string

// UnmarshalYAML reads a repository or a map of them.
func (u *Upstream) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		*u = Upstream{"default": s}
		return nil
	}
	var m map[string]string
	if err := n.Decode(&m); err != nil {
		return fmt.Errorf("upstream is a repository (github.com/owner/name) or a map of compose services to repositories: %w", err)
	}
	*u = m
	return nil
}

// For is the repository of one compose service ("" when none is named).
func (u Upstream) For(compose string) string {
	if r, ok := u[compose]; ok {
		return r
	}
	return u["default"]
}

// IsZero says the service sets no range at all.
func (u UpdateRange) IsZero() bool { return u.Default == "" && len(u.ByCompose) == 0 }

// For is the range of one compose service: its own, else the default ("" when neither is set).
func (u UpdateRange) For(compose string) string {
	if r, ok := u.ByCompose[compose]; ok {
		return r
	}
	return u.Default
}

// Ranges are every range the service sets, the default first, then by compose service in name order (for validation).
func (u UpdateRange) Ranges() []struct{ Compose, Range string } {
	var out []struct{ Compose, Range string }
	if u.Default != "" {
		out = append(out, struct{ Compose, Range string }{"", u.Default})
	}
	keys := make([]string, 0, len(u.ByCompose))
	for k := range u.ByCompose {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, struct{ Compose, Range string }{k, u.ByCompose[k]})
	}
	return out
}

// Notify is where a host finds its notification credentials. No credential enters the manifest. Secrets names the mode-0600 YAML file with the secrets
// the host's notifiers name (default ~/.config/hermes/notify-secrets.yaml). NtfyEnv is the M2 stopgap, a file in the format the bash scripts source
// (NTFY_URL, NTFY_TOPIC, NTFY_TOKEN), used when the manifest declares no notifiers; the notification function replaces it.
type Notify struct {
	NtfyEnv string `yaml:"ntfy_env,omitempty"` // relative to the home directory, or absolute (the witness only)
	Secrets string `yaml:"secrets,omitempty"`  // relative to the home directory, or absolute
}

// Job is a cron job on a host that Hermes watches without running it. The usual way to see a job is to wrap its crontab line in `hermes job run <name> --`;
// a job that already leaves a trace can name it instead (Artifact), and then needs no wrapper.
type Job struct {
	// MaxAge is how long the job may go without succeeding before the status page says so (a Go duration, 1m to 8760h). Several times the interval it runs at.
	// A job has either MaxAge or Schedule and Grace.
	MaxAge string `yaml:"max_age,omitempty"`
	// Schedule is when the job is due, in the tasks' form ("daily 04:13", "sun 03:00", "every 6h"; UTC), for a job that does not run at a fixed time
	// (a laptop's timer that catches up when it is back). It is due at the first scheduled time after its last success; from then it is pending (a
	// /notices line, no alert) for Grace, then stale. Needs Grace, and no MaxAge.
	Schedule string `yaml:"schedule,omitempty"`
	// Grace is how long a scheduled job may stay due before it is stale (a Go duration, 1m to 720h).
	Grace string `yaml:"grace,omitempty"`
	// Artifact, if set, is a file (relative to the home directory, or absolute) the job writes when it succeeds: it counts as having succeeded when the
	// file was modified within MaxAge. Failure cannot be seen this way, only that it stopped.
	Artifact string `yaml:"artifact,omitempty"`
	// Alert false is for a job whose script already pushes its own failures: a run that fails is then shown on the page and in the API but is not a
	// /problems line (so no second push) until the job has gone MaxAge without succeeding. A job that stops running is always reported. Default true.
	Alert *bool  `yaml:"alert,omitempty"`
	Notes string `yaml:"notes,omitempty"`
}

// Alerts says whether a failed run of the job is reported as a problem at once (the default).
func (j Job) Alerts() bool { return j.Alert == nil || *j.Alert }

// Task modes. A task that is off never runs; a dry-run builds and records its plan but changes nothing (the default); on applies the plan.
const (
	ModeOff    = "off"
	ModeDryRun = "dry-run"
	ModeOn     = "on"
)

// Maintenance is a host's scheduled upkeep. Each field is one task; a task that is not listed does not run on this host.
type Maintenance struct {
	Selftest  *TaskConfig      `yaml:"selftest,omitempty"`   // does nothing: proves the scheduler, the state database and the status of a task on this host
	Prune     *PruneConfig     `yaml:"prune,omitempty"`      // per-commit CI image tags, dangling images, old build cache
	CIVolumes *CIVolumesConfig `yaml:"ci-volumes,omitempty"` // what failed CI jobs leave behind: volumes, and optionally stopped job containers and anonymous volumes
	DiskGuard *DiskGuardConfig `yaml:"disk-guard,omitempty"` // stops the CI runners when free disk gets low
	// IconDigest sends the weekly ntfy digest of icons that are stale, unreadable or gone upstream, for the whole fleet. Witness only, and the host needs notify.
	IconDigest *TaskConfig `yaml:"icon-digest,omitempty"`
	// Digest sends the weekly fleet digest (docs/digest.md) on the routes digest and digest-push. Witness only; needs declared notifiers.
	Digest *TaskConfig `yaml:"digest,omitempty"`
	// Update applies the in-range updates of the services this host updates (hermes update all: its own, and the groups it is the home of), one at a
	// time, and sends one digest per run: applied, rolled back, held, and newer versions outside the range not announced before (hermes #278).
	Update *TaskConfig `yaml:"update,omitempty"`
	// HARepairs re-ignores the Home Assistant Repairs notices listed in Ignore that Supervisor raises again after every restart (docs/tasks.md).
	HARepairs *HARepairsConfig `yaml:"ha-repairs,omitempty"`
	// ProviderNotices reads the providers' maintenance feeds and tells the owner of what can touch a server (docs/provider-notices.md). Only on the hosts
	// of provider_notices.hosts.
	ProviderNotices *TaskConfig `yaml:"provider-notices,omitempty"`
}

// Defaults of the ha-repairs task.
const (
	DefaultHARepairsURL       = "http://127.0.0.1:8123"
	DefaultHARepairsTokenFile = ".config/hermes/ha-token"
)

// HARepairsConfig is the ha-repairs task: each run it lists Home Assistant's Repairs issues and ignores the active ones named in Ignore that are not
// ignored yet. It touches nothing else in Repairs. The access token is read from TokenFile on every run; it is never in the manifest.
type HARepairsConfig struct {
	TaskConfig `yaml:",inline"`
	URL        string   `yaml:"url,omitempty"`        // Home Assistant's base URL, http or https, no path (default http://127.0.0.1:8123)
	TokenFile  string   `yaml:"token_file,omitempty"` // a long-lived admin token, mode 0600, one line; relative to the home directory or absolute (default .config/hermes/ha-token)
	Ignore     []string `yaml:"ignore"`               // required: domain/issue_id of each issue to ignore, each hassio/unsupported_system_*
}

// Defaults of the prune and ci-volumes tasks.
const (
	DefaultBuildCacheOlderThan = "168h"
	DefaultSupersededKeep      = 1 // superseded images kept per repository as rollback points
	DefaultVolumesOlderThan    = "6h"
)

// PruneConfig is the prune task: it may remove only the kinds of object listed here, and nothing else (docs/rollout/tasks-and-icons.md, rule 1).
type PruneConfig struct {
	TaskConfig `yaml:",inline"`
	// CIImageTags are repository patterns (git.rootiest.dev/rootiest/*-ci) whose tags other than :latest are removed when no container uses them. Empty removes none.
	CIImageTags         []string `yaml:"ci_image_tags,omitempty"`
	DanglingImages      *bool    `yaml:"dangling_images,omitempty"`        // untagged images nothing uses (default true)
	BuildCacheOlderThan string   `yaml:"build_cache_older_than,omitempty"` // unused build cache older than this (default 168h)
	// SupersededOlderThan turns on the superseded-tags kind (off unless set): tagged images that no container uses, of a repository a container here
	// runs a newer image of, built longer ago than this. SupersededKeep (default 1) of the newest such images per repository stay as rollback points.
	SupersededOlderThan string `yaml:"superseded_older_than,omitempty"`
	SupersededKeep      *int   `yaml:"superseded_keep,omitempty"`
	// OrphanedOlderThan turns on the orphaned kind (off unless set): tagged images that no container uses, pulled from a registry (they carry its
	// digest), of a repository no container here runs and no ci_image_tags pattern matches, built longer ago than this.
	OrphanedOlderThan string `yaml:"orphaned_older_than,omitempty"`
}

// CIVolumesConfig is the ci-volumes task. Volumes named GITEA-ACTIONS-TASK-* that no container references are removed once older than VolumesOlderThan.
// The further rules are off unless set, because they differ per host (Heracles's maintain.sh does the first two, Atlas's script none; Heracles's
// runner is the one that leaks job networks, each holding a /16 of Docker's address pool).
type CIVolumesConfig struct {
	TaskConfig                `yaml:",inline"`
	VolumesOlderThan          string `yaml:"volumes_older_than,omitempty"`           // default 6h: a CI job older than that is not running
	ContainersOlderThan       string `yaml:"containers_older_than,omitempty"`        // stopped containers named GITEA-ACTIONS-* older than this (off if empty)
	AnonymousVolumesOlderThan string `yaml:"anonymous_volumes_older_than,omitempty"` // unreferenced volumes with a 64-hex name older than this (off if empty)
	NetworksOlderThan         string `yaml:"networks_older_than,omitempty"`          // networks named GITEA-ACTIONS-* that no container is on, older than this (off if empty)
}

// DiskGuardConfig is the disk-guard task: it watches free space on the filesystem Docker keeps its data on and, under Low, stops the containers of the
// services in Stop (the CI runners, so CI can never crowd out the standby data). Sizes are like "6GiB" (1024-based) or "6GB" (1000-based).
type DiskGuardConfig struct {
	TaskConfig `yaml:",inline"`
	Path       string   `yaml:"path,omitempty"`   // default: the Engine's data directory (the filesystem that actually fills), asked from Docker
	Low        string   `yaml:"low"`              // required: under this much free space the guard trips
	Resume     string   `yaml:"resume,omitempty"` // free space needed before auto_resume starts what it stopped; default Low + 2GiB (hysteresis, so it cannot flap)
	Stop       []string `yaml:"stop,omitempty"`   // services (manifest ids) whose containers are stopped; none means it only reports
	// AutoResume is off by default: a stopped runner stays stopped until a person starts it, and the status page says so.
	AutoResume bool `yaml:"auto_resume,omitempty"`
	// PruneFirst runs the prune task's plan before stopping anything, when that task is on (default true): freeing space may make stopping unnecessary.
	PruneFirst *bool `yaml:"prune_first,omitempty"`
}

// ParseSize reads a size such as "6GiB", "6GB", "512MiB" or "1.5GiB" into bytes. KiB, MiB, GiB and TiB are 1024-based, kB, MB, GB and TB 1000-based.
func ParseSize(s string) (int64, error) {
	units := []struct {
		suffix string
		mult   float64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"kB", 1e3}}
	for _, u := range units {
		if num, ok := strings.CutSuffix(strings.TrimSpace(s), u.suffix); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
			if err != nil || v <= 0 || v > 1e6 {
				return 0, fmt.Errorf("%q is not a size (for example 6GiB or 500MB)", s)
			}
			return int64(v * u.mult), nil
		}
	}
	return 0, fmt.Errorf("%q is not a size: say the unit (for example 6GiB or 500MB)", s)
}

// TaskConfig is what every task takes. Mode defaults to dry-run, Timeout to 10m, MaxObjects to 200 and MaxGB to 20.
type TaskConfig struct {
	Mode       string `yaml:"mode,omitempty"`
	Schedule   string `yaml:"schedule"`          // see internal/schedule (UTC unless a zone follows the time)
	Timeout    string `yaml:"timeout,omitempty"` // a Go duration, 1s to 24h
	MaxObjects int    `yaml:"max_objects,omitempty"`
	MaxGB      int    `yaml:"max_gb,omitempty"`
}

// Check kinds for components without a hostname. Target is a container name (z2m), the border router's base URL (otbr),
// container:port (matter), host:port (mqtt), or Home Assistant's base URL, "supervisor" on a haos host (bluetooth, devices).
const (
	CheckZ2M       = "z2m"       // Zigbee2MQTT: the container runs and is not unhealthy, its web frontend answers; detail: paired devices
	CheckOTBR      = "otbr"      // Thread border router: its REST API says leader, router or child; detail: role and routers
	CheckMatter    = "matter"    // Matter server: the container runs and is not unhealthy and its port answers; detail: nodes
	CheckMQTT      = "mqtt"      // MQTT broker: answers a CONNECT with a CONNACK (any return code, "not authorised" too: no credentials are sent)
	CheckBluetooth = "bluetooth" // Home Assistant's Bluetooth: an adapter that scans; detail: connected and visible devices
	CheckDevices   = "devices"   // the devices labelled in Home Assistant (docs/devices.md): the critical ones are online; detail: how many are online
)

// TargetSupervisor is the target of a bluetooth or devices check on a haos host: Home Assistant through the Supervisor, with the add-on's own token.
const TargetSupervisor = "supervisor"

// Check is one component check.
type Check struct {
	Kind   string `yaml:"kind"`
	Target string `yaml:"target"`
}

// Backup is a backup report (the JSON restic's job writes) that the host passes on to the status page at /backup/<id>.json. The id is the
// one the hub's catalog uses for the service; Service, when set, names the manifest service the backup is of.
type Backup struct {
	ID      string `yaml:"id"`
	Report  string `yaml:"report"` // path of the report file, relative to the home directory (or absolute)
	Service string `yaml:"service,omitempty"`
	// A backup of a service in a failover group moves with the group (docs/rollout/backups-and-icon-deploys.md, M5d): while the group is served away from this host, the host
	// that serves it backs the data up and publishes the report. Paths are the directories that hold it there (relative to the home directory);
	// none: the service's compose directory on that host, which holds its data and its standby copy. Stays keeps the backup here whatever the
	// group does (the hub's status history, which each host keeps for itself). A backup of no service may have paths, but cannot move.
	Paths []string `yaml:"paths,omitempty"`
	Stays bool     `yaml:"stays,omitempty"`
	// Dumps are the database dumps that belong to the backup, file names under the job's stage/dumps (dumps.sh names them after their
	// container: wakapi-db.sql, librechat-mongodb.archive). On a host with backup_job, Paths is required and holds where the data is on this host
	// (docs/rollout/backups-and-icon-deploys.md, M5e).
	Dumps []string `yaml:"dumps,omitempty"`
}

// Service is one Compose project, or a group of them.
type Service struct {
	Name      string            `yaml:"name,omitempty"`
	Group     string            `yaml:"group,omitempty"`      // joins projects that form one stack
	Compose   string            `yaml:"compose"`              // directory under the host's home
	ComposeOn map[string]string `yaml:"compose_on,omitempty"` // per-host override of compose, where a host keeps it elsewhere
	Home      string            `yaml:"home,omitempty"`       // single-owner services: the preferred host
	Fallbacks []string          `yaml:"fallbacks,omitempty"`
	// Failover names the failover group the service moves with (docs/rollout/failover.md), or "none" to leave it where it is. Unset, it is adopted by its home's
	// largest group when it has a copy there, and hermes manifest check says so.
	Failover    string            `yaml:"failover,omitempty"`
	Live        []string          `yaml:"live,omitempty"` // run on all of these at once (instead of home)
	Budget      Budget            `yaml:"budget,omitempty"`
	Criticality string            `yaml:"criticality,omitempty"` // low, medium or high
	Logo        string            `yaml:"logo,omitempty"`        // an icon from rootiest-icons, by file name without .svg (rootiest-status); "none" if it has no logo
	Icons       map[string]string `yaml:"icons,omitempty"`       // further icons by role (favicon-ok: icon-ok), same names
	// IconTargets are the places the service shows an icon, each naming the upstream file it should be a copy of and how to look at it (docs/rollout/tasks-and-icons.md, M2e).
	IconTargets []IconTarget `yaml:"icon_targets,omitempty"`
	// IconsUntracked says why a service that has a logo lists no icon targets ("set from the UI, no URL serves it"); it silences icon-untracked.
	IconsUntracked string   `yaml:"icons_untracked,omitempty"`
	Health         Health   `yaml:"health,omitempty"`
	Data           []Data   `yaml:"data,omitempty"`
	Replica        *Replica `yaml:"replica,omitempty"`      // shadow replication of Data to the fallbacks (docs/rollout/replication.md)
	PublicPorts    []int    `yaml:"public_ports,omitempty"` // host ports the service may publish on every interface (80 and 443 for Caddy)
	Edge           *Edge    `yaml:"edge,omitempty"`
	VersionLock    *Lock    `yaml:"version_lock,omitempty"`
	// Update is the range an update may move the service's image tag in (docs/rollout/failover.md, "Newer versions"): patch, minor, or none (updated by hand:
	// nothing is applied, newer versions are reported). Unset, the tag the compose file names is kept (its image is refreshed within it, as before)
	// and newer versions are reported. Not with a version_lock other than none: the lock names the version. A map gives a compose service a range
	// of its own (UpdateRange).
	Update UpdateRange `yaml:"update,omitempty"`
	// Changelog is where the service's release notes are, for the update's report of newer versions, when its image does not say (its
	// org.opencontainers.image.source label) or says wrong: an http(s) URL, where {version} is replaced with the version's tag.
	Changelog string `yaml:"changelog,omitempty"`
	// Upstream is the repository the service's image comes from (github.com/owner/name), for its releases when the image is built here, and for its
	// security advisories. A map gives compose services their own. Not needed when the image's source label names it.
	Upstream Upstream `yaml:"upstream,omitempty"`
	// AcceptedAdvisories are the security advisories the owner lives with, by ID (GHSA-...), each with the reason. One is not warned of until its
	// author names a version that fixes it.
	AcceptedAdvisories map[string]string `yaml:"accepted_advisories,omitempty"`
	// Heartbeat behavior (docs/rollout/heartbeat.md).
	StandbyContainers  map[string][]string `yaml:"standby_containers,omitempty"`   // host -> containers there that are standby copies even though the service runs live
	PausedWhenPromoted bool                `yaml:"paused_when_promoted,omitempty"` // expected stopped while this host's promoted marker exists
	Watch              string              `yaml:"watch,omitempty"`                // "ignore": never reported as a problem
	// StandbyCopy is NoStandbyCopy when a failover group's service is meant to have no installed copy of its Data on the backups (CopyMissing).
	StandbyCopy string `yaml:"standby_copy,omitempty"`
	// ComposeDiffers are the keys of the service's compose ("gitea.networks.hooks_net", "gitea.environment.X") a backup's may differ in from the
	// home's: the backup needs them (docs/rollout/second-backup.md, "Compose drift"). check-standby warns of any other difference.
	ComposeDiffers []string `yaml:"compose_differs,omitempty"`
	RunnerDB       string   `yaml:"runner_db,omitempty"` // Gitea's SQLite database (relative to the home directory), opened read-only to find CI runners it has not heard from
	Notes          string   `yaml:"notes,omitempty"`
	// ComposeExceptions excuse the service's Compose project from rules of the compose standard (hermes compose check), each with a reason.
	ComposeExceptions []ComposeException `yaml:"compose_exceptions,omitempty"`
}

// IconTarget is one place a service shows an icon. Source is the file of rootiest-icons it should equal. How it is looked at is exactly one of
// Verify (read the deployed bytes and compare them) or Record (nothing can be read back: a person records the deployment with hermes icons mark).
type IconTarget struct {
	Source string      `yaml:"source"`           // a path under icons/ of rootiest-icons, any format (color/raster/rootiest-notes/apple-touch-icon.png)
	Host   string      `yaml:"host,omitempty"`   // the host that carries the deployment (default: the service's home host)
	Verify *IconVerify `yaml:"verify,omitempty"` // how to read the deployed file
	Record bool        `yaml:"record,omitempty"` // it cannot be read back: Hermes keeps a deployment record instead
	Note   string      `yaml:"note,omitempty"`
}

// IconVerify says where the deployed bytes are: exactly one of File, Container with Path, or URL.
type IconVerify struct {
	File      string `yaml:"file,omitempty"`      // a file on the host, relative to the home directory or absolute
	Container string `yaml:"container,omitempty"` // a container on the host; with Path, a file inside it
	Path      string `yaml:"path,omitempty"`
	URL       string `yaml:"url,omitempty"` // what the service serves (http or https)
}

// Budget is what a fallback host must have free before it may take the service.
type Budget struct {
	RAMMB  int `yaml:"ram_mb,omitempty"`
	DiskGB int `yaml:"disk_gb,omitempty"`
}

// Health is how the service's own health is probed. {host} is replaced with the tailnet address of the host being probed.
type Health struct {
	HTTP string `yaml:"http,omitempty"`
	TCP  string `yaml:"tcp,omitempty"`
}

// Data is one thing to keep a standby copy of.
type Data struct {
	Path   string `yaml:"path,omitempty"`   // under the host's home; with Volume, inside that volume ("" = the whole volume, kind files only)
	Volume string `yaml:"volume,omitempty"` // the data lives in this Docker named volume (docs/rollout/replication.md), not under the home directory
	// Container is a running container that has Volume mounted. Hermes reads the volume through Docker's read-only archive endpoint of that container (the volume itself is
	// root-only), so it is required for a replicated volume.
	Container string `yaml:"container,omitempty"`
	// Mount is where a running container has this folder bind-mounted (Portainer's /data), for data that is under the home directory (Path) but root-only: Hermes
	// reads it through the container's archive endpoint, as it reads a volume. Files only; not with Volume.
	Mount string `yaml:"mount,omitempty"`
	// Pause holds the container paused while Hermes copies the data out of it (files only): for data that cannot be copied consistently while it is
	// written, Portainer's BoltDB. Only when the container is running; thawed always, and not while the kill switch is set (docs/rollout/replication.md, the cutover).
	Pause    bool     `yaml:"pause,omitempty"`
	Kind     string   `yaml:"kind"`
	Exclude  []string `yaml:"exclude,omitempty"`  // files only
	Interval string   `yaml:"interval,omitempty"` // how often a standby copy is refreshed (default per kind)
	// Volatile (sqlite only) names the tables the application writes all the time (sessions, caches, logs): when a replica and its source differ only in
	// these tables the comparison says "explained" and not "mismatch" (docs/rollout/replication.md, how a match is judged).
	Volatile []string `yaml:"volatile,omitempty"`
	// InstallIgnore (sqlite only) names the tables (usage) and columns (user_token.last_access) that change with mere use: a service that runs live on
	// the standby host is not stopped to install a copy that differs only in these.
	InstallIgnore []string `yaml:"install_ignore,omitempty"`
	// IgnoreMode (files only) leaves permission bits out of the comparison with the old pull's copy, for one that does not preserve them (the bash snapshot copies
	// with cp -r under a umask). Hermes's own copy keeps them either way.
	IgnoreMode bool `yaml:"ignore_mode,omitempty"`
	// Standby is where the old pull keeps its copy of this data on a To host (relative to its home), which Hermes's copy is compared with. Default: Path,
	// which is right where the standby directory mirrors the owner's (docker/pocket-id/data/pocket-id.db on both).
	Standby string `yaml:"standby,omitempty"`
}

// Replica is a service's shadow replication (docs/rollout/replication.md): Hermes on each To host keeps its own copy of the data and compares it with the bash pull's.
type Replica struct {
	TaskConfig `yaml:",inline"`
	// From is the host that holds the live data (default: the service's home) and To the hosts that keep a copy (default: its fallbacks). A service that runs on
	// several hosts at once (the hub's support desk, ntfy) has no home, so it must say both.
	From string   `yaml:"from,omitempty"`
	To   []string `yaml:"to,omitempty"`
	// Stamp is a file on the From host (relative to its home) that the old snapshot job writes when it has finished: when it changes, Hermes takes its own
	// snapshot at once, so that the two are seconds apart and can be compared. Without it Hermes snapshots at the schedule's interval.
	Stamp string `yaml:"stamp,omitempty"`
	// InstalledStamp is the same stamp as the old pull left it on a To host (relative to its home), once it had installed that snapshot. Hermes compares its
	// copy with the old pull's only when the two stamps are equal, so it never compares copies of different moments.
	InstalledStamp string `yaml:"installed_stamp,omitempty"`
	// Install makes Hermes install its verified copies into the standby paths on the To hosts, which the old pull did (the cutover, docs/rollout/replication.md):
	// the old snapshot job and pull are retired, so Stamp goes, and InstalledStamp, if kept, only stops Hermes while the old pull still writes it.
	// Every service the same old pull fills (the same installed_stamp) switches together.
	Install bool `yaml:"install,omitempty"`
}

// Edge is how the service is reached from outside.
type Edge struct {
	Hostnames []string `yaml:"hostnames"`
	Flip      *Flip    `yaml:"flip,omitempty"`
}

// Flip names the per-node files that switch where an edge host sends the service's traffic.
type Flip struct {
	Caddy string `yaml:"caddy,omitempty"`
	Shim  string `yaml:"shim,omitempty"`
}

// Lock pins what a standby must run so it matches the owner.
type Lock struct {
	Image string `yaml:"image"`
}

// Parse reads a manifest and rejects unknown fields (a typo must not silently do nothing). It does not validate the content;
// call Validate.
func Parse(r io.Reader) (*Manifest, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("manifest is empty")
		}
		return nil, fmt.Errorf("manifest: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("manifest: %w", err)
		}
		return nil, errors.New("manifest: multiple YAML documents are not allowed")
	}
	return &m, nil
}

// Load reads and parses the manifest at path.
func Load(path string) (*Manifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Parse(f)
}

// ComposeDir is the Compose directory of the service on host: the per-host override if there is one, else the default.
func (s Service) ComposeDir(host string) string {
	if d, ok := s.ComposeOn[host]; ok {
		return d
	}
	return s.Compose
}

// ReplicaSubjects returns the subject names recorded in state.db for a service's replicated data (a SQLite file's base name, or a files
// tree's base name followed by "/"), in manifest order and without duplicates. BoltDB entries are omitted because install replicates them
// as part of the files tree that holds them.
func (s Service) ReplicaSubjects() []string {
	var out []string
	seen, seenTree := map[string]bool{}, map[string]bool{}
	for _, d := range s.Data {
		name := path.Base(d.Path)
		if d.Volume != "" {
			if d.Kind == KindFiles && d.Path == "" {
				name = d.Volume
			}
			if d.Standby == "" || d.Container == "" {
				continue
			}
		}
		switch {
		case d.Kind == KindSQLite && !seen[name]:
			seen[name] = true
			out = append(out, name)
		case d.Kind == KindFiles && !seenTree[name]:
			seenTree[name] = true
			out = append(out, name+"/")
		}
	}
	return out
}

// NoLogo is the explicit "this service has no logo" value of Service.Logo.
const NoLogo = "none"

// Lint returns advisory notes that do not make a manifest invalid: services that have not said whether they have a logo, and services that name no
// failover group but were adopted into one or would be left behind.
// HostOrder is every host in deploy order: those DeployOrder lists, in its order, then the rest by name. listed says how many come from
// DeployOrder (the first listed hosts of the result).
func (m *Manifest) HostOrder() (hosts []string, listed int) {
	seen := map[string]bool{}
	for _, n := range m.DeployOrder {
		if _, ok := m.Hosts[n]; ok && !seen[n] {
			hosts = append(hosts, n)
			seen[n] = true
		}
	}
	listed = len(hosts)
	for _, n := range sortedKeys(m.Hosts) {
		if !seen[n] {
			hosts = append(hosts, n)
		}
	}
	return hosts, listed
}

func (m *Manifest) Lint() []string {
	notes := m.failoverNotes()
	for _, id := range sortedKeys(m.Services) {
		if m.Services[id].Logo == "" {
			notes = append(notes, fmt.Sprintf("services.%s.logo: not set (use an icon from rootiest-icons, or %q if it has none)", id, NoLogo))
		}
	}
	if len(m.DeployOrder) > 0 {
		hosts, listed := m.HostOrder()
		for _, n := range hosts[listed:] {
			notes = append(notes, fmt.Sprintf("deploy_order: %s is not listed (a deploy takes it after the listed hosts, by name)", n))
		}
	}
	return notes
}

// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/hass"
	"git.rootiest.dev/rootiest/hermes/internal/manifest"
)

// CheckSpec is one component check to run.
type CheckSpec struct {
	ID, Kind, Target string
}

// Env is what the checks need from the outside: the Docker CLI (for container state and `docker exec`) and an HTTP GET. Tests replace both.
type Env struct {
	// Docker runs `docker <args>` and returns its standard output.
	Docker func(ctx context.Context, args ...string) (string, error)
	// Get fetches a URL with a 5 s limit and returns the body, the status and how long it took.
	Get func(ctx context.Context, url string) (body []byte, status int, took time.Duration, err error)
	// MatterNodes counts a Matter server's nodes through its API, where Docker is nil (a Home Assistant OS host, docs/haos.md).
	MatterNodes func(ctx context.Context, port string) (int, error)
	// Bluetooth asks the Home Assistant at a check's target about its Bluetooth integration, and says how long the answer took.
	Bluetooth func(ctx context.Context, target string) (hass.Bluetooth, time.Duration, error)
	// Devices watches the devices labelled in Home Assistant; it keeps what it knows between runs.
	Devices *DeviceWatch
}

// HAOSEnv is the environment of a Home Assistant OS host, which gives Hermes no Docker: net/http, and the Matter server's API for its nodes.
func HAOSEnv(home string) Env {
	e := DefaultEnv(home)
	e.Docker = nil
	e.MatterNodes = MatterNodes
	return e
}

// dockerCheckTimeout bounds a single docker CLI call in DefaultEnv so a hung container or daemon cannot freeze /checks.
var dockerCheckTimeout = 15 * time.Second

// DefaultEnv uses the docker CLI and net/http. home is where Hermes keeps its Home Assistant token.
func DefaultEnv(home string) Env {
	return Env{
		Bluetooth: askHome(home, (*hass.Session).Bluetooth),
		Devices:   NewDeviceWatch(home),
		Docker: func(ctx context.Context, args ...string) (string, error) {
			ctx, cancel := context.WithTimeout(ctx, dockerCheckTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, "docker", args...)
			cmd.WaitDelay = 2 * time.Second
			out, err := cmd.Output()
			return string(out), err
		},
		Get: func(ctx context.Context, url string) ([]byte, int, time.Duration, error) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				return nil, 0, 0, err
			}
			start := time.Now()
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return nil, 0, 0, err
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			return b, resp.StatusCode, time.Since(start), nil
		},
	}
}

// ChecksFor turns a host's manifest checks into specs, sorted by id.
func ChecksFor(h manifest.Host) []CheckSpec {
	var out []CheckSpec
	for _, id := range sortedChecks(h.Checks) {
		out = append(out, CheckSpec{ID: id, Kind: h.Checks[id].Kind, Target: h.Checks[id].Target})
	}
	return out
}

func sortedChecks(m map[string]manifest.Check) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// RunChecks runs the checks and returns the lines of /checks: "<id> up <n>ms <detail>", "<id> down <why>", or "<id> unknown <why>" when
// what would know could not be asked (bluetooth, devices). <n>ms is how long the
// component took to answer (rounded up, at least 1), which the status page charts as its response time.
func RunChecks(ctx context.Context, specs []CheckSpec, env Env) []string {
	var out []string
	for _, s := range specs {
		switch s.Kind {
		case manifest.CheckZ2M:
			out = append(out, checkZ2M(ctx, env, s))
		case manifest.CheckOTBR:
			out = append(out, checkOTBR(ctx, env, s))
		case manifest.CheckMatter:
			out = append(out, checkMatter(ctx, env, s))
		case manifest.CheckMQTT:
			out = append(out, checkMQTT(ctx, s))
		case manifest.CheckBluetooth:
			out = append(out, checkBluetooth(ctx, env, s))
		case manifest.CheckDevices:
			out = append(out, env.Devices.Check(ctx, s))
		default:
			out = append(out, fmt.Sprintf("%s down unknown check kind %s", s.ID, s.Kind))
		}
	}
	return out
}

// containerOK reports whether a container is running and not unhealthy, else why not, in report.sh's words.
func containerOK(ctx context.Context, env Env, name string) (bool, string) {
	out, err := env.Docker(ctx, "inspect", "-f", "{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}", name)
	st := strings.TrimSpace(out)
	switch {
	case err != nil || st == "":
		return false, "container " + name + " missing"
	case st == "running unhealthy":
		return false, "container unhealthy"
	case strings.HasPrefix(st, "running"):
		return true, ""
	}
	return false, "container " + strings.Fields(st)[0]
}

func ms(d time.Duration) int {
	m := int(math.Ceil(float64(d) / float64(time.Millisecond)))
	if m < 1 {
		m = 1
	}
	return m
}

func plural(n string, noun string) string {
	if n == "1" {
		return "1 " + noun
	}
	if n == "" {
		n = "?"
	}
	return n + " " + noun + "s"
}

func checkZ2M(ctx context.Context, env Env, s CheckSpec) string {
	if ok, why := containerOK(ctx, env, s.Target); !ok {
		return s.ID + " down " + why
	}
	ip, _ := env.Docker(ctx, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", s.Target)
	_, status, took, err := env.Get(ctx, "http://"+strings.TrimSpace(ip)+":8099/")
	if err != nil || status != 200 {
		return s.ID + " down frontend not answering"
	}
	n, _ := env.Docker(ctx, "exec", s.Target, "sh", "-c", `grep -cE '"type":"(Router|EndDevice)"' /config/zigbee2mqtt/database.db`)
	return fmt.Sprintf("%s up %dms %s", s.ID, ms(took), plural(strings.TrimSpace(n), "device"))
}

func checkOTBR(ctx context.Context, env Env, s CheckSpec) string {
	body, status, took, err := env.Get(ctx, strings.TrimRight(s.Target, "/")+"/node")
	var node struct {
		State       string `json:"state"`
		RouterCount *int   `json:"routerCount"`
		NetworkName string `json:"networkName"`
	}
	if err != nil || status != 200 || json.Unmarshal(body, &node) != nil || node.State == "" {
		return s.ID + " down border router API not answering"
	}
	switch node.State {
	case "leader", "router", "child":
		routers, name := "?", node.NetworkName
		if node.RouterCount != nil {
			routers = strconv.Itoa(*node.RouterCount)
		}
		if name == "" {
			name = "?"
		}
		return fmt.Sprintf("%s up %dms %s, %s routers on %s", s.ID, ms(took), node.State, routers, name)
	}
	return s.ID + " down border router is " + node.State
}

func checkMatter(ctx context.Context, env Env, s CheckSpec) string {
	i := strings.LastIndex(s.Target, ":")
	container, port := s.Target[:i], s.Target[i+1:]
	if env.Docker == nil { // no Docker (Home Assistant OS): the server's port, and its API for the nodes
		_, status, took, err := env.Get(ctx, "http://127.0.0.1:"+port+"/")
		if err != nil || status != 200 {
			return s.ID + " down server not answering on " + port
		}
		n := ""
		if env.MatterNodes != nil {
			if c, err := env.MatterNodes(ctx, port); err == nil {
				n = strconv.Itoa(c)
			}
		}
		return fmt.Sprintf("%s up %dms %s", s.ID, ms(took), plural(n, "node"))
	}
	if ok, why := containerOK(ctx, env, container); !ok {
		return s.ID + " down " + why
	}
	_, status, took, err := env.Get(ctx, "http://127.0.0.1:"+port+"/")
	if err != nil || status != 200 {
		return s.ID + " down server not answering on " + port
	}
	raw, _ := env.Docker(ctx, "exec", container, "sh", "-c", "cat /data/[0-9]*.json")
	n := ""
	var doc struct {
		Nodes map[string]json.RawMessage `json:"nodes"`
	}
	if json.NewDecoder(strings.NewReader(raw)).Decode(&doc) == nil && doc.Nodes != nil {
		n = strconv.Itoa(len(doc.Nodes))
	}
	return fmt.Sprintf("%s up %dms %s", s.ID, ms(took), plural(n, "node"))
}

// mqttConnect is a bare MQTT 3.1.1 CONNECT (clean session, 10 s keepalive, client id "hermes-check", no credentials).
var mqttConnect = []byte{0x10, 0x18, 0, 4, 'M', 'Q', 'T', 'T', 4, 2, 0, 10, 0, 12, 'h', 'e', 'r', 'm', 'e', 's', '-', 'c', 'h', 'e', 'c', 'k'}

// mqttTimeout bounds the connect and the wait for the broker's answer.
var mqttTimeout = 5 * time.Second

// checkMQTT asks a broker to connect and counts any CONNACK as an answer: a broker that refuses a client with no credentials ("not authorised") is up,
// and a port that only accepts connections is not enough. The broker logs one refused connection per check.
func checkMQTT(ctx context.Context, s CheckSpec) string {
	start := time.Now()
	d := net.Dialer{Timeout: mqttTimeout}
	conn, err := d.DialContext(ctx, "tcp", s.Target)
	if err != nil {
		return s.ID + " down not answering on " + s.Target
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(mqttTimeout))
	ack := make([]byte, 4)
	if _, err := conn.Write(mqttConnect); err != nil {
		return s.ID + " down broker closed the connection"
	}
	if _, err := io.ReadFull(conn, ack); err != nil {
		return s.ID + " down broker did not answer a connect"
	}
	if ack[0] != 0x20 || ack[1] != 2 {
		return s.ID + " down not an MQTT broker"
	}
	return fmt.Sprintf("%s up %dms answers MQTT", s.ID, ms(time.Since(start)))
}

// ChecksCache runs the checks in the background now and every interval, so neither startup nor a request waits on Docker or a component.
type ChecksCache struct {
	mu    sync.RWMutex
	lines []string
	at    time.Time
}

// NewChecksCache starts the checks in the background; they stop when ctx ends. With no specs it never runs anything.
func NewChecksCache(ctx context.Context, specs []CheckSpec, env Env, interval time.Duration) *ChecksCache {
	c := &ChecksCache{}
	if len(specs) == 0 {
		return c
	}
	run := func() {
		lines := RunChecks(ctx, specs, env)
		c.mu.Lock()
		c.lines, c.at = lines, time.Now()
		c.mu.Unlock()
	}
	go func() {
		run()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				run()
			}
		}
	}()
	return c
}

// Lines returns the latest results, or none once they are five minutes old (the old heartbeat served an empty page then).
func (c *ChecksCache) Lines() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.at.IsZero() || time.Since(c.at) > staleAfter {
		return nil
	}
	return c.lines
}

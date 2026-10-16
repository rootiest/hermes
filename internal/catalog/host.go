// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// ReadHost gathers the machine's facts. procRoot is "/proc" in production; tests point it at a fixture directory.
func ReadHost(procRoot, hermesVersion string) HostFacts {
	h := HostFacts{CPUs: runtime.NumCPU(), Hermes: hermesVersion}
	h.Hostname, _ = os.Hostname()
	h.Kernel = readTrim(filepath.Join(procRoot, "sys/kernel/osrelease"))

	mem := parseMeminfo(filepath.Join(procRoot, "meminfo"))
	h.MemTotalMB = mem["MemTotal"] / 1024
	h.MemAvailMB = mem["MemAvailable"] / 1024
	h.SwapTotalMB = mem["SwapTotal"] / 1024
	h.SwapUsedMB = (mem["SwapTotal"] - mem["SwapFree"]) / 1024

	if f := strings.Fields(readTrim(filepath.Join(procRoot, "loadavg"))); len(f) >= 3 {
		for i := 0; i < 3; i++ {
			h.Load[i], _ = strconv.ParseFloat(f[i], 64)
		}
	}
	if f := strings.Fields(readTrim(filepath.Join(procRoot, "uptime"))); len(f) >= 1 {
		up, _ := strconv.ParseFloat(f[0], 64)
		h.UptimeSeconds = int64(up)
	}
	if v := readTrim(filepath.Join(procRoot, "sys/net/ipv4/ip_nonlocal_bind")); v != "" {
		b := v == "1"
		h.NonlocalBind = &b
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs("/", &st); err == nil {
		h.DiskTotalGB = round1(float64(st.Blocks) * float64(st.Bsize) / 1e9)
		h.DiskFreeGB = round1(float64(st.Bavail) * float64(st.Bsize) / 1e9)
	}
	return h
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// parseMeminfo returns /proc/meminfo values in kB, keyed by name.
func parseMeminfo(path string) map[string]int {
	out := map[string]int{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		var kb int
		if _, err := fmt.Sscanf(strings.TrimSpace(rest), "%d", &kb); err == nil {
			out[name] = kb
		}
	}
	return out
}

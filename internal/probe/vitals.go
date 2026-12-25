// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Vitals are the host numbers the status page judges a host on: the early warning for a host running out of memory.
type Vitals struct {
	MemAvailPct *int
	SwapUsedPct *int
	PSISome     string // memory pressure, avg60, as the kernel prints it ("0.12")
	PSIFull     string
	Temp        *int // CPU package, whole degrees C, from real sensors only
	Load        string
	Cores       int
	DiskUsedPct *int // root filesystem, as df rounds it (up)
	RootRO      *int // 1 when the root filesystem is marked read-only, else 0
}

// statfs is syscall.Statfs (a variable for the tests).
var statfs = syscall.Statfs

// stRDONLY is the mount flag of a read-only filesystem (ST_RDONLY, statvfs(3)). btrfs sets it too when it stops writing after an error; ext4 did until
// Linux 6.12 (and its stable backports), and now only refuses the writes: see RefusesWrites.
const stRDONLY = 1

// ReadOnly says whether the filesystem of path is read-only; one that cannot be asked is not said to be.
func ReadOnly(path string) bool {
	var st syscall.Statfs_t
	return statfs(path, &st) == nil && st.Flags&stRDONLY != 0
}

// makeFile makes an empty file in dir and removes it (a variable for the tests).
var makeFile = func(dir string) error {
	p := filepath.Join(dir, ".write-check")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	return os.Remove(p)
}

// RefusesWrites says whether the filesystem of dir, a folder of Hermes's own, takes no writes: it is read-only, or a file cannot be made there because the
// kernel stopped writing after an error, which not every filesystem shows in its flags. Another failure (no such folder, a full disk) is not that.
func RefusesWrites(dir string) bool {
	if ReadOnly(dir) {
		return true
	}
	err := makeFile(dir)
	return errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EIO)
}

// ReadVitals reads the numbers. proc is "/proc", sys is "/sys", root the filesystem to measure; tests point them at fixtures.
func ReadVitals(proc, sys, root string) Vitals {
	v := Vitals{Cores: runtime.NumCPU()}
	mem := kb(filepath.Join(proc, "meminfo"))
	if t := mem["MemTotal"]; t > 0 {
		p := mem["MemAvailable"] * 100 / t
		v.MemAvailPct = &p
	}
	if st := mem["SwapTotal"]; st > 0 {
		p := (st - mem["SwapFree"]) * 100 / st
		v.SwapUsedPct = &p
	}
	if f, err := os.Open(filepath.Join(proc, "pressure", "memory")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 3 {
				continue
			}
			_, avg60, ok := strings.Cut(fields[2], "=")
			if !ok {
				continue
			}
			switch fields[0] {
			case "some":
				v.PSISome = avg60
			case "full":
				v.PSIFull = avg60
			}
		}
		f.Close()
	}
	hw, _ := filepath.Glob(filepath.Join(sys, "class", "hwmon", "hwmon*"))
	sort.Strings(hw)
	for _, h := range hw {
		switch strings.TrimSpace(readFile(filepath.Join(h, "name"))) {
		case "coretemp", "k10temp", "zenpower", "cpu_thermal": // cpu_thermal: a Raspberry Pi's SoC
			if m, err := strconv.Atoi(strings.TrimSpace(readFile(filepath.Join(h, "temp1_input")))); err == nil {
				t := m / 1000
				v.Temp = &t
			}
		}
		if v.Temp != nil {
			break
		}
	}
	if f := strings.Fields(readFile(filepath.Join(proc, "loadavg"))); len(f) > 0 {
		v.Load = f[0]
	}
	var st syscall.Statfs_t
	if err := statfs(root, &st); err == nil {
		ro := int(st.Flags & stRDONLY)
		v.RootRO = &ro
		if p, ok := ceilPercent(uint64(st.Blocks-st.Bfree), uint64(st.Bavail)); ok {
			v.DiskUsedPct = &p
		}
	}
	return v
}

// Lines renders the vitals in the heartbeat's format, without the leading "beat" line, in its order. Missing values are left out.
func (v Vitals) Lines() []string {
	var out []string
	add := func(k string, val any) { out = append(out, fmt.Sprintf("%s %v", k, val)) }
	if v.MemAvailPct != nil {
		add("mem_avail_pct", *v.MemAvailPct)
	}
	if v.SwapUsedPct != nil {
		add("swap_used_pct", *v.SwapUsedPct)
	}
	if v.PSISome != "" {
		add("psi_some", v.PSISome)
	}
	if v.PSIFull != "" {
		add("psi_full", v.PSIFull)
	}
	if v.Temp != nil {
		add("temp", *v.Temp)
	}
	if v.Load != "" {
		out = append(out, fmt.Sprintf("load %s %d", v.Load, v.Cores))
	}
	if v.DiskUsedPct != nil {
		add("disk_used_pct", *v.DiskUsedPct)
	}
	if v.RootRO != nil {
		add("root_ro", *v.RootRO)
	}
	return out
}

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

// kb returns /proc/meminfo values in kB.
func kb(path string) map[string]int {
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
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(rest), "%d", &n); err == nil {
			out[name] = n
		}
	}
	return out
}

// ceilPercent is the figure df prints as Use%: used out of used plus what an ordinary user can still have, rounded up.
func ceilPercent(used, avail uint64) (int, bool) {
	if used+avail == 0 {
		return 0, false
	}
	return int((used*100 + used + avail - 1) / (used + avail)), true
}

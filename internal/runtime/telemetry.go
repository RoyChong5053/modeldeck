package runtime

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MemAvailableMB reads MemAvailable from /proc/meminfo, in MB.
func MemAvailableMB() int64 {
	return meminfoField("MemAvailable:")
}

func MemTotalMB() int64 {
	return meminfoField("MemTotal:")
}

func meminfoField(key string) int64 {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, key) {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, _ := strconv.ParseInt(fields[1], 10, 64)
				return kb / 1024
			}
		}
	}
	return 0
}

// GroupRSSKB sums the memory pressure of every process whose process group
// id == pgid (anonymous + shmem pages, see pidMemKB).
func GroupRSSKB(pgid int) int64 {
	if pgid <= 0 {
		return 0
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	var total int64
	for _, de := range entries {
		if !de.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(de.Name())
		if err != nil {
			continue
		}
		if procGroup(pid) != pgid {
			continue
		}
		if rss := pidMemKB(pid); rss > 0 {
			total += rss
		}
	}
	return total
}

func procGroup(pid int) int {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// Format: pid (comm) state ppid pgrp ...
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return 0
	}
	fields := strings.Fields(s[i+2:])
	if len(fields) < 3 {
		return 0
	}
	pgrp, _ := strconv.Atoi(fields[2])
	return pgrp
}

// pidMemKB returns the process's real memory pressure: RssAnon + RssShmem.
//
// VmRSS would be wrong for the scheduler: a model launched with --load-mode
// mmap maps its multi-GB weight files into the address space, and those file
// pages count toward RSS even though the kernel can drop them at any time
// (the weights live in VRAM). A 35B model showed VmRSS 18.5GB while RssAnon
// was 0.8GB — planning against RSS made such a model look like it needed
// 20GB of RAM and refused to start on a machine that had plenty.
// Shmem counts because it is not file-backed reclaimable cache. Kernels
// without the RssAnon field (pre-3.4, effectively nonexistent) fall back to
// VmRSS so the sample is never silently zero.
func pidMemKB(pid int) int64 {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	return memKBFromStatus(string(b))
}

// memKBFromStatus parses the memory lines of /proc/<pid>/status.
func memKBFromStatus(status string) int64 {
	var anon, shmem, vmRSS int64
	var haveAnon bool
	for _, line := range strings.Split(status, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		var kb int64
		fmt.Sscanf(val, "%d", &kb)
		switch key {
		case "RssAnon":
			anon += kb
			haveAnon = true
		case "RssShmem":
			shmem += kb
			haveAnon = true
		case "VmRSS":
			vmRSS = kb
		}
	}
	if !haveAnon {
		return vmRSS
	}
	return anon + shmem
}

// GPUStats is a thin wrapper over nvidia-smi. ok is false when no GPU/tool.
type GPUStats struct {
	OK      bool
	FreeMB  int64
	UsedMB  int64
	TotalMB int64
	Name    string
	UtilPct int64
	TempC   int64
	PerPID  map[int]int64
}

var gpuMu sync.Mutex

func ReadGPU() GPUStats {
	gpuMu.Lock()
	defer gpuMu.Unlock()
	out := GPUStats{PerPID: map[int]int64{}}
	// One query for the card facts: name, used, free, total, util, temp.
	b, err := exec.Command("nvidia-smi",
		"--query-gpu=name,memory.used,memory.free,memory.total,utilization.gpu,temperature.gpu",
		"--format=csv,noheader,nounits").Output()
	if err != nil {
		return out
	}
	line := strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0])
	if line == "" {
		return out
	}
	parts := strings.Split(line, ",")
	if len(parts) < 6 {
		return out
	}
	// The name may itself contain commas: keep the leading fields as the name.
	out.Name = strings.TrimSpace(strings.Join(parts[:len(parts)-5], ","))
	out.UsedMB, _ = strconv.ParseInt(strings.TrimSpace(parts[len(parts)-5]), 10, 64)
	out.FreeMB, _ = strconv.ParseInt(strings.TrimSpace(parts[len(parts)-4]), 10, 64)
	out.TotalMB, _ = strconv.ParseInt(strings.TrimSpace(parts[len(parts)-3]), 10, 64)
	out.UtilPct, _ = strconv.ParseInt(strings.TrimSpace(parts[len(parts)-2]), 10, 64)
	out.TempC, _ = strconv.ParseInt(strings.TrimSpace(parts[len(parts)-1]), 10, 64)
	out.OK = true

	// Per-process usage
	b, err = exec.Command("nvidia-smi",
		"--query-compute-apps=pid,used_memory",
		"--format=csv,noheader,nounits").Output()
	if err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			parts := strings.Split(l, ",")
			if len(parts) < 2 {
				continue
			}
			pid, err := strconv.Atoi(strings.TrimSpace(parts[0]))
			if err != nil {
				continue
			}
			mb, _ := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			out.PerPID[pid] += mb
		}
	}
	return out
}

// CPUInfo describes the host CPU.
type CPUInfo struct {
	Model string  `json:"model"`
	Cores int     `json:"cores"`
	Load1 float64 `json:"load1"`
	// Usage is the share of CPU time that was busy between the previous and
	// the current sample, in percent. Unlike Load1 it is not scaled by the
	// core count: 100 means every core was saturated. On Android the load
	// average counts uninterruptible tasks too, so it is a poor utilisation
	// signal and the WebUI prefers this value.
	Usage float64 `json:"usage"`
}

var (
	cpuUsageMu   sync.Mutex
	cpuLastTotal uint64
	cpuLastIdle  uint64
	cpuLastUsage float64
)

// sampleCPUUsage returns the busy share of all cores since the previous call.
// The first call has no baseline and returns 0; the WebUI polls every couple
// of seconds, so the next call is accurate.
func sampleCPUUsage() float64 {
	cpuUsageMu.Lock()
	defer cpuUsageMu.Unlock()

	idle, total, ok := cpuTimes()
	if !ok || total == 0 {
		return cpuLastUsage
	}
	if cpuLastTotal == 0 || total < cpuLastTotal || idle < cpuLastIdle {
		// first sample, or the counters wrapped / were reset
		cpuLastTotal, cpuLastIdle = total, idle
		return cpuLastUsage
	}
	dTotal := total - cpuLastTotal
	dIdle := idle - cpuLastIdle
	cpuLastTotal, cpuLastIdle = total, idle
	if dTotal == 0 {
		return cpuLastUsage
	}
	busy := float64(dTotal-dIdle) * 100 / float64(dTotal)
	if busy < 0 {
		busy = 0
	} else if busy > 100 {
		busy = 100
	}
	cpuLastUsage = busy
	return cpuLastUsage
}

// cpuTimes reads the aggregate "cpu" line of /proc/stat and returns the idle
// (idle+iowait) and total jiffies. iowait counts as idle because a core waiting
// on disk is not running anything.
func cpuTimes() (idle, total uint64, ok bool) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		if len(fields) < 5 {
			return 0, 0, false
		}
		vals := make([]uint64, 0, len(fields))
		for _, f := range fields {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				return 0, 0, false
			}
			vals = append(vals, v)
		}
		for _, v := range vals {
			total += v
		}
		idle = vals[3] + vals[4] // idle + iowait
		return idle, total, true
	}
	return 0, 0, false
}

// androidCPUUsage asks top for its aggregate CPU line. Android app sandboxes
// sometimes deny /proc/stat (or return a per-app view) while top still reports
// the real system-wide numbers.
func androidCPUUsage() float64 {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "top", "-n", "1", "-b").Output()
	if err != nil {
		return sampleCPUUsage()
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "%cpu") || !strings.Contains(line, "%idle") {
			continue
		}
		var total, idle, iow float64
		for _, f := range strings.Fields(line) {
			switch {
			case strings.HasSuffix(f, "%cpu"):
				total, _ = strconv.ParseFloat(strings.TrimSuffix(f, "%cpu"), 64)
			case strings.HasSuffix(f, "%idle"):
				idle, _ = strconv.ParseFloat(strings.TrimSuffix(f, "%idle"), 64)
			case strings.HasSuffix(f, "%iow"):
				iow, _ = strconv.ParseFloat(strings.TrimSuffix(f, "%iow"), 64)
			}
		}
		if total > 0 {
			busy := (total - idle - iow) * 100 / total
			if busy < 0 {
				busy = 0
			} else if busy > 100 {
				busy = 100
			}
			return busy
		}
	}
	return sampleCPUUsage()
}

// androidCPUUsageFromHelper reads the usage percentage published by the root
// helper script (/data/local/tmp/cpu-stat.sh). The Termux app sandbox cannot
// read /proc/stat, so the helper samples it as root and exposes the result in
// a world-readable file.
func androidCPUUsageFromHelper() (float64, bool) {
	b, err := os.ReadFile("/data/local/tmp/modeldeck-cpu")
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil || v < 0 || v > 100 {
		return 0, false
	}
	return v, true
}

func cpuUsage() float64 {
	if runtime.GOOS == "android" {
		if v, ok := androidCPUUsageFromHelper(); ok {
			return v
		}
		return androidCPUUsage()
	}
	return sampleCPUUsage()
}

// load1 returns the 1-minute load average. The Termux app sandbox denies
// /proc/loadavg, but uptime prints the same values.
func load1() float64 {
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(b))
		if len(fields) > 0 {
			v, _ := strconv.ParseFloat(fields[0], 64)
			return v
		}
	}
	if runtime.GOOS == "android" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "uptime").Output()
		if err == nil {
			s := string(out)
			if i := strings.Index(s, "load average:"); i >= 0 {
				fields := strings.Fields(s[i+len("load average:"):])
				if len(fields) > 0 {
					v, _ := strconv.ParseFloat(strings.TrimSuffix(fields[0], ","), 64)
					return v
				}
			}
		}
	}
	return 0
}

// MemInfo describes host memory.
type MemInfo struct {
	TotalMB     int64 `json:"total_mb"`
	AvailableMB int64 `json:"available_mb"`
	UsedMB      int64 `json:"used_mb"`
}

// HostInfo is the identity and the hardware status of the machine deck runs on.
// It is what lets the same WebUI be told apart across several devices.
type HostInfo struct {
	Hostname string   `json:"hostname"`
	Label    string   `json:"label,omitempty"`
	GPU      GPUStats `json:"gpu"`
	CPU      CPUInfo  `json:"cpu"`
	Mem      MemInfo  `json:"mem"`
	UptimeS  int64    `json:"uptime_s"`
	Version  string   `json:"version"`
}

// ReadCPU reads the CPU model, core count, 1-minute load average and the
// utilisation sampled since the previous call.
func ReadCPU() CPUInfo {
	out := CPUInfo{}
	var hardware string
	b, err := os.ReadFile("/proc/cpuinfo")
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			switch {
			case out.Model == "" && strings.HasPrefix(line, "model name"):
				if i := strings.Index(line, ":"); i >= 0 {
					out.Model = strings.TrimSpace(line[i+1:])
				}
			case hardware == "" && strings.HasPrefix(line, "Hardware"):
				if i := strings.Index(line, ":"); i >= 0 {
					hardware = strings.TrimSpace(line[i+1:])
				}
			case strings.HasPrefix(line, "processor"):
				out.Cores++
			}
		}
	}
	if out.Model == "" {
		// Android ARM kernels expose the SoC through "Hardware" or getprop
		// instead of the x86 "model name" field.
		out.Model = hardware
	}
	if out.Model == "" {
		for _, prop := range []string{"ro.soc.model", "ro.board.platform", "ro.hardware"} {
			if v := androidProp(prop); v != "" {
				out.Model = v
				break
			}
		}
	}
	if out.Model == "" {
		out.Model = "unknown CPU"
	}
	out.Load1 = load1()
	out.Usage = cpuUsage()
	return out
}

// androidProp reads an Android system property, returning "" when getprop is
// unavailable or the property is unset.
func androidProp(name string) string {
	out, err := exec.Command("getprop", name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ReadMem reads total/available/used memory in MB.
func ReadMem() MemInfo {
	total := MemTotalMB()
	avail := MemAvailableMB()
	return MemInfo{TotalMB: total, AvailableMB: avail, UsedMB: total - avail}
}

// ReadUptime returns the host uptime in seconds.
func ReadUptime() int64 {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	secs, _ := strconv.ParseFloat(fields[0], 64)
	return int64(secs)
}

// DeviceName returns a name that identifies the machine. Android (Termux)
// reports "localhost" for every phone, so the device model is used there.
func DeviceName() string {
	h, _ := os.Hostname()
	if h != "" && h != "localhost" {
		return h
	}
	if out, err := exec.Command("getprop", "ro.product.model").Output(); err == nil {
		if m := strings.TrimSpace(string(out)); m != "" {
			return m
		}
	}
	if h == "" {
		return "unknown"
	}
	return h
}

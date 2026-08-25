package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"telegram-pc-ai/internal/protocol"
)

// SystemInfoResult is the payload of get_system_info.
type SystemInfoResult struct {
	Hostname     string    `json:"hostname"`
	OS           string    `json:"os"`
	Architecture string    `json:"architecture"`
	CPUCount     int       `json:"cpu_count"`
	LoadAverage  []float64 `json:"load_average,omitempty"`
	CPUPercent   float64   `json:"cpu_percent,omitempty"`
	MemoryTotal  string    `json:"memory_total"`
	MemoryUsed   string    `json:"memory_used"`
	MemoryPct    float64   `json:"memory_percent"`
	DiskTotal    string    `json:"disk_total"`
	DiskUsed     string    `json:"disk_used"`
	DiskPct      float64   `json:"disk_percent"`
	Uptime       string    `json:"uptime"`
}

func (e *Executor) systemInfo(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	hostname, _ := os.Hostname()
	info := &SystemInfoResult{
		Hostname:     hostname,
		OS:           osDescription(),
		Architecture: runtime.GOARCH,
		CPUCount:     runtime.NumCPU(),
	}

	if load, err := loadAverage(); err == nil {
		info.LoadAverage = load
		if info.CPUCount > 0 {
			info.CPUPercent = round1(load[0] / float64(info.CPUCount) * 100)
		}
	}
	if total, available, err := memoryInfo(); err == nil && total > 0 {
		used := total - available
		info.MemoryTotal = humanBytes(total)
		info.MemoryUsed = humanBytes(used)
		info.MemoryPct = round1(float64(used) / float64(total) * 100)
	}
	// Disk figures describe the filesystem holding the user's home directory,
	// which is what "how full is my disk?" almost always means.
	root, _ := os.UserHomeDir()
	if root == "" {
		root = "/"
	}
	if total, free, err := diskInfo(root); err == nil && total > 0 {
		used := total - free
		info.DiskTotal = humanBytes(total)
		info.DiskUsed = humanBytes(used)
		info.DiskPct = round1(float64(used) / float64(total) * 100)
	}
	if up, err := uptime(); err == nil {
		info.Uptime = humanDuration(up)
	}
	return info, nil, nil
}

// DiskUsageResult is the payload of disk_usage.
type DiskUsageResult struct {
	Path     string  `json:"path"`
	Total    string  `json:"total"`
	Used     string  `json:"used"`
	Free     string  `json:"free"`
	UsedPct  float64 `json:"used_percent"`
	TotalRaw uint64  `json:"total_bytes"`
	FreeRaw  uint64  `json:"free_bytes"`
}

func (e *Executor) diskUsage(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Path string `json:"path"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	target := a.Path
	if target == "" {
		home, _ := os.UserHomeDir()
		target = home
	}
	resolved, pathErr := e.paths.Resolve(target, true)
	if pathErr != nil {
		return nil, nil, pathErr
	}
	total, free, err := diskInfo(resolved)
	if err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot stat filesystem: %v", err)
	}
	used := total - free
	pct := 0.0
	if total > 0 {
		pct = round1(float64(used) / float64(total) * 100)
	}
	return &DiskUsageResult{
		Path: resolved, Total: humanBytes(total), Used: humanBytes(used),
		Free: humanBytes(free), UsedPct: pct, TotalRaw: total, FreeRaw: free,
	}, nil, nil
}

// ---------------------------------------------------------------------------
// Platform helpers
// ---------------------------------------------------------------------------

// osDescription prefers the distribution's pretty name on Linux and falls back
// to the Go runtime name elsewhere.
func osDescription() string {
	if runtime.GOOS == "linux" {
		if f, err := os.Open("/etc/os-release"); err == nil {
			defer f.Close()
			scanner := bufio.NewScanner(f)
			for scanner.Scan() {
				if name, ok := strings.CutPrefix(scanner.Text(), "PRETTY_NAME="); ok {
					return strings.Trim(name, `"`)
				}
			}
		}
	}
	return runtime.GOOS
}

func loadAverage() ([]float64, error) {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 3 {
		return nil, fmt.Errorf("unexpected /proc/loadavg format")
	}
	out := make([]float64, 3)
	for i := 0; i < 3; i++ {
		v, err := strconv.ParseFloat(fields[i], 64)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// memoryInfo returns total and available bytes. MemAvailable is used rather
// than MemFree because cache and buffers are reclaimable.
func memoryInfo() (total, available uint64, err error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		kb, convErr := strconv.ParseUint(fields[0], 10, 64)
		if convErr != nil {
			continue
		}
		switch key {
		case "MemTotal":
			total = kb * 1024
		case "MemAvailable":
			available = kb * 1024
		}
	}
	if total == 0 {
		return 0, 0, fmt.Errorf("could not read memory information")
	}
	return total, available, nil
}

func diskInfo(path string) (total, free uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	total = st.Blocks * uint64(st.Bsize)
	// Bavail, not Bfree: the reserved blocks are not usable by the user.
	free = st.Bavail * uint64(st.Bsize)
	return total, free, nil
}

func uptime() (time.Duration, error) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("unexpected /proc/uptime format")
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, err
	}
	return time.Duration(secs * float64(time.Second)), nil
}

func humanBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit && exp < 4; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTP"[exp])
}

func humanDuration(d time.Duration) string {
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}

func round1(f float64) float64 {
	return float64(int(f*10+0.5)) / 10
}

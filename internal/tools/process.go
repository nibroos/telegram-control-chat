package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"telegram-pc-ai/internal/protocol"
)

// clockTicks is the kernel's USER_HZ. It is 100 on every mainstream Linux
// build; sysconf(_SC_CLK_TCK) is not reachable without cgo.
const clockTicks = 100.0

// cpuSampleWindow is how long the two /proc/[pid]/stat samples are spaced.
// Without a second sample the only available figure is the process's lifetime
// average, which answers "what has used CPU since boot" rather than the
// question the user actually asked.
const cpuSampleWindow = 300 * time.Millisecond

// ProcessInfo is one row of get_processes.
type ProcessInfo struct {
	PID      int     `json:"pid"`
	PPID     int     `json:"ppid,omitempty"`
	Name     string  `json:"name"`
	CPU      float64 `json:"cpu"`
	MemoryMB float64 `json:"memory"`
	State    string  `json:"state,omitempty"`
	Command  string  `json:"command,omitempty"`
	User     string  `json:"user,omitempty"`
	Started  string  `json:"started,omitempty"`
}

// ProcessListResult is the payload of get_processes.
type ProcessListResult struct {
	Processes []ProcessInfo `json:"processes"`
	Total     int           `json:"total"`
	Truncated bool          `json:"truncated,omitempty"`
}

func (e *Executor) processes(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Filter string `json:"filter"`
		Limit  int    `json:"limit"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	limit := a.Limit
	if limit <= 0 || limit > 200 {
		limit = 30
	}

	list, err := sampleProcesses(ctx)
	if err != nil {
		return nil, nil, err
	}
	filter := strings.ToLower(strings.TrimSpace(a.Filter))
	if filter != "" {
		var kept []ProcessInfo
		for _, p := range list {
			if strings.Contains(strings.ToLower(p.Name), filter) ||
				strings.Contains(strings.ToLower(p.Command), filter) {
				kept = append(kept, p)
			}
		}
		list = kept
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].CPU > list[j].CPU })

	total := len(list)
	truncated := false
	if len(list) > limit {
		list = list[:limit]
		truncated = true
	}
	if list == nil {
		list = []ProcessInfo{}
	}
	return &ProcessListResult{Processes: list, Total: total, Truncated: truncated}, nil, nil
}

func (e *Executor) process(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		PID int `json:"pid"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	if a.PID <= 0 {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument, "pid must be a positive integer")
	}
	if _, statErr := os.Stat(filepath.Join("/proc", strconv.Itoa(a.PID))); statErr != nil {
		return nil, nil, protocol.Errorf(protocol.ErrProcessNotFound, "no process with pid %d", a.PID)
	}
	list, err := sampleProcesses(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range list {
		if p.PID == a.PID {
			return p, nil, nil
		}
	}
	return nil, nil, protocol.Errorf(protocol.ErrProcessNotFound, "no process with pid %d", a.PID)
}

// StopProcessResult is the payload of stop_process.
type StopProcessResult struct {
	PID     int    `json:"pid"`
	Name    string `json:"name"`
	Signal  string `json:"signal"`
	Stopped bool   `json:"stopped"`
	Message string `json:"message"`
}

func (e *Executor) stopProcess(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		PID   int  `json:"pid"`
		Force bool `json:"force"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	if a.PID <= 1 {
		// pid 1 is init: killing it takes the machine down.
		return nil, nil, protocol.Errorf(protocol.ErrPermissionDenied, "refusing to signal pid %d", a.PID)
	}
	if a.PID == os.Getpid() || a.PID == os.Getppid() {
		return nil, nil, protocol.Errorf(protocol.ErrPermissionDenied,
			"refusing to stop the PC agent itself (pid %d)", a.PID)
	}
	stat, err := readProcess(a.PID)
	if err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrProcessNotFound, "no process with pid %d", a.PID)
	}
	// Only the invoking user's own processes may be signalled. The kernel would
	// refuse anyway, but failing here produces a clear message instead of EPERM.
	if stat.uid != os.Getuid() {
		return nil, nil, protocol.Errorf(protocol.ErrPermissionDenied,
			"pid %d (%s) belongs to another user", a.PID, stat.name)
	}

	sig := syscall.SIGTERM
	sigName := "SIGTERM"
	if a.Force {
		sig = syscall.SIGKILL
		sigName = "SIGKILL"
	}
	if err := syscall.Kill(a.PID, sig); err != nil {
		return nil, nil, protocol.Errorf(protocol.ErrExecutionFailed, "kill %d: %v", a.PID, err)
	}

	// Confirm rather than assume: the specification is explicit that a tool
	// must not report success it has not observed.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := readProcess(a.PID); err != nil {
			return &StopProcessResult{PID: a.PID, Name: stat.name, Signal: sigName, Stopped: true,
				Message: "Process exited."}, nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, protocol.Errorf(protocol.ErrCancelled, "cancelled while waiting for pid %d to exit", a.PID)
		case <-time.After(100 * time.Millisecond):
		}
	}
	return &StopProcessResult{
		PID: a.PID, Name: stat.name, Signal: sigName, Stopped: false,
		Message: "Signal delivered but the process is still running after 3 seconds.",
	}, nil, nil
}

// ---------------------------------------------------------------------------
// /proc parsing
// ---------------------------------------------------------------------------

type procStat struct {
	pid       int
	ppid      int
	name      string
	state     string
	jiffies   uint64
	rssPages  uint64
	uid       int
	startTime uint64
	command   string
}

// sampleProcesses reads /proc twice so CPU percentages describe the current
// moment rather than the lifetime of each process.
func sampleProcesses(ctx context.Context) ([]ProcessInfo, *protocol.Error) {
	first, err := snapshot()
	if err != nil {
		return nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot read /proc: %v", err)
	}
	select {
	case <-ctx.Done():
		return nil, protocol.Errorf(protocol.ErrCancelled, "cancelled")
	case <-time.After(cpuSampleWindow):
	}
	second, err := snapshot()
	if err != nil {
		return nil, protocol.Errorf(protocol.ErrExecutionFailed, "cannot read /proc: %v", err)
	}

	pageSize := uint64(os.Getpagesize())
	users := map[int]string{}
	out := make([]ProcessInfo, 0, len(second))
	for pid, cur := range second {
		cpu := 0.0
		if prev, ok := first[pid]; ok && cur.jiffies >= prev.jiffies {
			delta := float64(cur.jiffies-prev.jiffies) / clockTicks
			cpu = round1(delta / cpuSampleWindow.Seconds() * 100)
		}
		name, ok := users[cur.uid]
		if !ok {
			name = lookupUser(cur.uid)
			users[cur.uid] = name
		}
		out = append(out, ProcessInfo{
			PID:      pid,
			PPID:     cur.ppid,
			Name:     cur.name,
			CPU:      cpu,
			MemoryMB: round1(float64(cur.rssPages*pageSize) / (1024 * 1024)),
			State:    stateName(cur.state),
			Command:  truncateString(cur.command, 300),
			User:     name,
		})
	}
	return out, nil
}

func snapshot() (map[int]procStat, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	out := make(map[int]procStat, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		// Processes come and go while /proc is being walked; a disappearing
		// entry is normal and is skipped rather than failing the whole call.
		st, err := readProcess(pid)
		if err != nil {
			continue
		}
		out[pid] = st
	}
	return out, nil
}

func readProcess(pid int) (procStat, error) {
	base := filepath.Join("/proc", strconv.Itoa(pid))
	raw, err := os.ReadFile(filepath.Join(base, "stat"))
	if err != nil {
		return procStat{}, err
	}
	st := procStat{pid: pid, uid: -1}

	// The comm field is parenthesised and may itself contain spaces and
	// parentheses, so the fields around it are located by the last ')'.
	line := string(raw)
	open := strings.IndexByte(line, '(')
	closeParen := strings.LastIndexByte(line, ')')
	if open < 0 || closeParen < 0 || closeParen < open {
		return procStat{}, os.ErrInvalid
	}
	st.name = line[open+1 : closeParen]
	fields := strings.Fields(line[closeParen+1:])
	// fields[0] is stat field 3 (state): pid and comm were consumed above, so
	// stat field N is fields[N-3]. rss is field 24, hence fields[21].
	if len(fields) < 22 {
		return procStat{}, os.ErrInvalid
	}
	st.state = fields[0]
	st.ppid, _ = strconv.Atoi(fields[1])
	utime, _ := strconv.ParseUint(fields[11], 10, 64)
	stime, _ := strconv.ParseUint(fields[12], 10, 64)
	st.jiffies = utime + stime
	st.startTime, _ = strconv.ParseUint(fields[19], 10, 64)
	rss, _ := strconv.ParseUint(fields[21], 10, 64)
	st.rssPages = rss

	if info, err := os.Stat(base); err == nil {
		if sys, ok := info.Sys().(*syscall.Stat_t); ok {
			st.uid = int(sys.Uid)
		}
	}
	if cmdline, err := os.ReadFile(filepath.Join(base, "cmdline")); err == nil && len(cmdline) > 0 {
		st.command = strings.TrimSpace(strings.ReplaceAll(string(cmdline), "\x00", " "))
	}
	return st, nil
}

func stateName(s string) string {
	switch s {
	case "R":
		return "running"
	case "S":
		return "sleeping"
	case "D":
		return "waiting"
	case "Z":
		return "zombie"
	case "T":
		return "stopped"
	case "I":
		return "idle"
	default:
		return s
	}
}

func lookupUser(uid int) string {
	if uid < 0 {
		return ""
	}
	if uid == os.Getuid() {
		if u := os.Getenv("USER"); u != "" {
			return u
		}
	}
	return strconv.Itoa(uid)
}

func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

package tools

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"telegram-pc-ai/internal/catalog"
	"telegram-pc-ai/internal/protocol"
	"telegram-pc-ai/internal/security"
)

// These tools read the live machine, so the assertions check shape and
// plausibility rather than exact values.

func TestSystemInfoReportsTheMachine(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("system information is read from /proc")
	}
	e, _ := newTestExecutor(t)

	res := run(t, e, catalog.SystemInfo, `{}`)
	if !res.Success {
		t.Fatalf("get_system_info failed: %v", res.Error)
	}
	var info SystemInfoResult
	if err := json.Unmarshal(res.Result, &info); err != nil {
		t.Fatal(err)
	}
	if info.Hostname == "" {
		t.Error("no hostname")
	}
	if info.CPUCount < 1 {
		t.Errorf("cpu_count = %d", info.CPUCount)
	}
	if info.MemoryTotal == "" || info.MemoryUsed == "" {
		t.Errorf("memory = %q of %q", info.MemoryUsed, info.MemoryTotal)
	}
	if info.MemoryPct <= 0 || info.MemoryPct > 100 {
		t.Errorf("memory_percent = %v", info.MemoryPct)
	}
	if info.DiskPct < 0 || info.DiskPct > 100 {
		t.Errorf("disk_percent = %v", info.DiskPct)
	}
	if info.Uptime == "" {
		t.Error("no uptime")
	}
	if info.Architecture != runtime.GOARCH {
		t.Errorf("architecture = %q, want %q", info.Architecture, runtime.GOARCH)
	}
}

func TestDiskUsageStaysInsideTheSandbox(t *testing.T) {
	e, root := newTestExecutor(t)

	res := run(t, e, catalog.DiskUsage, `{"path":"`+root+`/projects"}`)
	if !res.Success {
		t.Fatalf("disk_usage failed: %v", res.Error)
	}
	var usage DiskUsageResult
	if err := json.Unmarshal(res.Result, &usage); err != nil {
		t.Fatal(err)
	}
	if usage.TotalRaw == 0 || usage.Total == "" {
		t.Fatalf("unexpected result %+v", usage)
	}

	if outside := run(t, e, catalog.DiskUsage, `{"path":"/etc"}`); outside.Success {
		t.Fatal("disk_usage reported on a path outside the sandbox")
	}
}

func TestGetProcessesFindsThisProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process information is read from /proc")
	}
	e, _ := newTestExecutor(t)

	res := run(t, e, catalog.Processes, `{"limit":200}`)
	if !res.Success {
		t.Fatalf("get_processes failed: %v", res.Error)
	}
	var list ProcessListResult
	if err := json.Unmarshal(res.Result, &list); err != nil {
		t.Fatal(err)
	}
	if list.Total == 0 {
		t.Fatal("no processes were reported")
	}
	self := os.Getpid()
	found := false
	for _, p := range list.Processes {
		if p.PID == self {
			found = true
			if p.Name == "" {
				t.Error("this process has no name")
			}
			if p.MemoryMB <= 0 {
				t.Errorf("memory = %v MB", p.MemoryMB)
			}
		}
		if p.CPU < 0 {
			t.Errorf("pid %d reported negative CPU %v", p.PID, p.CPU)
		}
	}
	if !found && !list.Truncated {
		t.Fatal("the test's own process was not listed")
	}
}

func TestGetProcessesFilters(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process information is read from /proc")
	}
	e, _ := newTestExecutor(t)

	res := run(t, e, catalog.Processes, `{"filter":"zzzz-no-such-process-zzzz"}`)
	if !res.Success {
		t.Fatalf("get_processes failed: %v", res.Error)
	}
	var list ProcessListResult
	if err := json.Unmarshal(res.Result, &list); err != nil {
		t.Fatal(err)
	}
	if list.Total != 0 {
		t.Fatalf("a filter matching nothing returned %d processes", list.Total)
	}
	// An empty list must still serialise as [], not null, so the model sees a
	// definite "nothing" rather than a missing field.
	if !strings.Contains(string(res.Result), `"processes":[]`) {
		t.Fatalf("empty result = %s", res.Result)
	}
}

func TestGetProcessByPID(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process information is read from /proc")
	}
	e, _ := newTestExecutor(t)

	res := run(t, e, catalog.Process, `{"pid":`+itoa(os.Getpid())+`}`)
	if !res.Success {
		t.Fatalf("get_process failed: %v", res.Error)
	}
	var info ProcessInfo
	if err := json.Unmarshal(res.Result, &info); err != nil {
		t.Fatal(err)
	}
	if info.PID != os.Getpid() {
		t.Fatalf("pid = %d", info.PID)
	}

	missing := run(t, e, catalog.Process, `{"pid":4194303}`)
	if missing.Success {
		t.Fatal("an implausible pid was found")
	}
	if missing.Error.Code != protocol.ErrProcessNotFound {
		t.Fatalf("code = %q, want PROCESS_NOT_FOUND", missing.Error.Code)
	}
	if bad := run(t, e, catalog.Process, `{"pid":-1}`); bad.Success {
		t.Fatal("a negative pid was accepted")
	}
}

// "What is using port 3000?" is the question this tool exists to answer, so the
// test opens a real listener and asks about it.
func TestNetworkConnectionsFindsAListener(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("socket information is read from /proc/net")
	}
	e, _ := newTestExecutor(t)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port

	res := run(t, e, catalog.NetworkConnections, `{"port":`+itoa(port)+`}`)
	if !res.Success {
		t.Fatalf("get_network_connections failed: %v", res.Error)
	}
	var out ConnectionsResult
	if err := json.Unmarshal(res.Result, &out); err != nil {
		t.Fatal(err)
	}
	if out.Total == 0 {
		t.Fatalf("the open listener on port %d was not found", port)
	}
	found := false
	for _, conn := range out.Connections {
		if conn.LocalPort == port {
			found = true
			if conn.State != "LISTEN" {
				t.Errorf("state = %q, want LISTEN", conn.State)
			}
			// The socket belongs to this test process, so it must be
			// attributable.
			if conn.PID != os.Getpid() {
				t.Errorf("pid = %d, want %d", conn.PID, os.Getpid())
			}
		}
	}
	if !found {
		t.Fatalf("port %d missing from %+v", port, out.Connections)
	}
}

func TestNetworkConnectionsValidatesPort(t *testing.T) {
	e, _ := newTestExecutor(t)

	for _, port := range []string{"-1", "65536", "999999"} {
		if res := run(t, e, catalog.NetworkConnections, `{"port":`+port+`}`); res.Success {
			t.Errorf("port %s was accepted", port)
		}
	}
}

func TestParseHexAddrDecodesProcNetFormat(t *testing.T) {
	cases := []struct {
		in   string
		ip   string
		port int
	}{
		{"0100007F:1F90", "127.0.0.1", 8080},
		{"00000000:0050", "0.0.0.0", 80},
		{"00000000000000000000000001000000:0BB8", "::1", 3000},
	}
	for _, tc := range cases {
		ip, port, err := parseHexAddr(tc.in)
		if err != nil {
			t.Errorf("parseHexAddr(%q) returned %v", tc.in, err)
			continue
		}
		if ip != tc.ip || port != tc.port {
			t.Errorf("parseHexAddr(%q) = %s:%d, want %s:%d", tc.in, ip, port, tc.ip, tc.port)
		}
	}
	for _, bad := range []string{"", "nocolon", "zz:1F90", "0100007F:zzzz"} {
		if _, _, err := parseHexAddr(bad); err == nil {
			t.Errorf("parseHexAddr(%q) was accepted", bad)
		}
	}
}

func TestHumanBytesReadsNaturally(t *testing.T) {
	cases := map[uint64]string{
		512:                    "512 B",
		1024:                   "1.0 KiB",
		1536:                   "1.5 KiB",
		1024 * 1024:            "1.0 MiB",
		3 * 1024 * 1024 * 1024: "3.0 GiB",
	}
	for in, want := range cases {
		if got := humanBytes(in); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

// The environment handed to a child must not carry the user's shell secrets.
func TestMinimalEnvDropsUnlistedVariables(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_should_not_be_inherited")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "should_not_be_inherited")
	e, _ := newTestExecutor(t)

	env := e.minimalEnv()
	joined := strings.Join(env, "\n")
	for _, secret := range []string{"GITHUB_TOKEN", "AWS_SECRET_ACCESS_KEY"} {
		if strings.Contains(joined, secret) {
			t.Errorf("%s was passed to the child process", secret)
		}
	}
	if !strings.Contains(joined, "PATH=") {
		t.Errorf("no PATH was passed to the child: %v", env)
	}
}

// exec.Command resolves a program against the parent's PATH, not cmd.Env, so
// the configured extra entries only work because lookPath applies them.
func TestExtraPathIsUsedToResolvePrograms(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "only-here")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho found\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	paths, err := security.NewPathPolicy(security.PathConfig{AllowedPaths: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	commands := security.NewCommandPolicy(security.CommandConfig{AllowedCommands: []string{"only-here"}})
	e := NewExecutor(paths, commands, Limits{ExtraPath: []string{dir}}, ScreenshotConfig{})

	if !strings.HasPrefix(e.ChildPath(), dir) {
		t.Fatalf("child PATH = %q, want it to start with %q", e.ChildPath(), dir)
	}
	resolved, lookErr := e.lookPath("only-here")
	if lookErr != nil {
		t.Fatalf("lookPath: %v", lookErr)
	}
	if resolved != script {
		t.Fatalf("resolved to %q, want %q", resolved, script)
	}

	// Without the extra entry the same program must not resolve.
	bare := NewExecutor(paths, commands, Limits{}, ScreenshotConfig{})
	if _, err := bare.lookPath("only-here"); err == nil {
		t.Fatal("the program resolved without its directory on the PATH")
	}
}

// A path-qualified name must not slip through this layer either.
func TestLookPathRejectsQualifiedNames(t *testing.T) {
	e, _ := newTestExecutor(t)
	for _, name := range []string{"/bin/sh", "./script.sh", "../go"} {
		if _, err := e.lookPath(name); err == nil {
			t.Errorf("lookPath accepted %q", name)
		}
	}
}

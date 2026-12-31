package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Imagine-27/fc-compose/pkg/guestwire"
)

var siblingProbeTimeout = 2 * time.Second

type guestConfig struct {
	Slot     int64
	Service  string
	IP       string
	Gateway  string
	Port     int
	CID      int64
	Siblings int
	// Named lists the caller-named sibling services from fc.svc, as name@ip:port.
	Named []namedSibling
}

type namedSibling struct {
	Name string
	Addr string
}

// parseNamedSiblings reads the fc.svc kernel argument: name@ip:port[,name@ip:port...].
// Entries that are not in that shape are dropped.
func parseNamedSiblings(v string) []namedSibling {
	var out []namedSibling
	for _, entry := range strings.Split(v, ",") {
		name, addr, ok := strings.Cut(strings.TrimSpace(entry), "@")
		if !ok || name == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(addr); err != nil {
			continue
		}
		out = append(out, namedSibling{Name: name, Addr: addr})
	}
	return out
}

// probeNamedSiblings reports which named siblings accept a TCP connection.
func probeNamedSiblings(named []namedSibling) ([]string, bool) {
	var okList []string
	for _, s := range named {
		conn, err := net.DialTimeout("tcp", s.Addr, siblingProbeTimeout)
		if err != nil {
			continue
		}
		_ = conn.Close()
		okList = append(okList, s.Name)
	}
	return okList, len(okList) == len(named)
}

// namedSiblingEnv gives the job each sibling's address: FC_SVC_POSTGRES16=172.16.4.10:5432.
func namedSiblingEnv(named []namedSibling) []string {
	var env []string
	for _, s := range named {
		key := strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(s.Name))
		env = append(env, fmt.Sprintf("FC_SVC_%s=%s", key, s.Addr))
	}
	return env
}

// cacheMountDir is where the guest mounts the tenant's dependency cache drive.
const cacheMountDir = "/run/cache"

// mountedCacheDir reports dir when it is a mount, and "" when it is not.
func mountedCacheDir(dir string) string {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil || !strings.Contains(string(raw), " "+dir+" ") {
		return ""
	}
	return dir
}

// cacheEnv points the job at the cache drive when one is mounted there.
func cacheEnv(dir string) []string {
	if mountedCacheDir(dir) == "" {
		return nil
	}
	return []string{"FC_CACHE_DIR=" + dir}
}

// toolCacheVars are the language tool caches on dir. The same directories are
// created on the drive before the job starts.
func toolCacheVars(dir string) [][2]string {
	return [][2]string{
		{"CARGO_HOME", dir + "/cargo"},
		{"CCACHE_DIR", dir + "/ccache"},
		{"GOCACHE", dir + "/go/build"},
		{"GOMODCACHE", dir + "/go/mod"},
		{"NPM_CONFIG_CACHE", dir + "/npm"},
		{"OPAMROOT", dir + "/opam"},
		{"PIP_CACHE_DIR", dir + "/pip"},
		{"RUSTUP_HOME", dir + "/rustup"},
	}
}

// withToolCache points Go, Rust, Node, Python, opam and ccache at dir.
// An empty dir leaves the environment alone. A variable already set, including
// the scratch default, is replaced: the process keeps the first value.
func withToolCache(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	set := map[string]string{}
	for _, kv := range toolCacheVars(dir) {
		set[kv[0]] = kv[1]
	}
	out := make([]string, 0, len(env)+len(set))
	seen := map[string]bool{}
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			out = append(out, kv)
			continue
		}
		if v, repl := set[key]; repl {
			if !seen[key] {
				out = append(out, key+"="+v)
				seen[key] = true
			}
			continue
		}
		out = append(out, kv)
	}
	for _, kv := range toolCacheVars(dir) {
		if !seen[kv[0]] {
			out = append(out, kv[0]+"="+kv[1])
		}
	}
	return out
}

// prepareToolCache creates the language tool cache directories on a mounted drive.
func prepareToolCache(dir string) {
	for _, kv := range toolCacheVars(dir) {
		_ = os.MkdirAll(kv[1], 0o777)
	}
}

// jobEnv adds the cache drive to env when it is mounted, and points the tools at it.
func jobEnv(env []string) []string {
	dir := mountedCacheDir(cacheMountDir)
	if dir == "" {
		return env
	}
	prepareToolCache(dir)
	env = append(env, "FC_CACHE_DIR="+dir)
	return withToolCache(env, dir)
}

// runnerMountDir is where the guest mounts the drive holding GitHub's Actions runner.
const runnerMountDir = "/run/actions-runner"

// runnerDevice returns the device named by the fc.runner kernel argument, or "" when the slot
// has no runner drive. Only a whole virtio disk name is accepted.
func runnerDevice(cmdline string) string {
	for _, tok := range strings.Fields(cmdline) {
		if v, ok := strings.CutPrefix(tok, "fc.runner="); ok && len(v) == 3 && strings.HasPrefix(v, "vd") && v[2] >= 'c' && v[2] <= 'z' {
			return "/dev/" + v
		}
	}
	return ""
}

// actionsRunnerDir is the runner to start: the mounted drive's when there is one, otherwise the
// image's own. "" means this guest has neither.
func actionsRunnerDir(dirs ...string) string {
	for _, d := range dirs {
		if _, err := os.Stat(filepath.Join(d, "bin", "Runner.Listener")); err == nil {
			return d
		}
	}
	return ""
}

// jobExitCode turns the runner's exit code into the job's. Asked to report the job's result, the
// runner exits with 100 plus it: 0 succeeded, 1 succeeded with issues, 2 failed, 3 canceled,
// 4 skipped, 5 abandoned (actions/runner TaskResultUtil). Any other code, 0 included, means the
// runner ended without running the job, which is never a pass.
func jobExitCode(runnerCode int) int {
	return endCode(false, runnerCode)
}

// stoppedAtLimit is the job's exit code when the guest interrupted the runner at the host's limit.
// The host ends a job with the same code when it has to stop the microVM itself.
const stoppedAtLimit = 124

// endCode is the job's exit code: stoppedAtLimit when the runner was interrupted at the limit,
// whatever it then said about the job, and otherwise what the runner's own code means.
func endCode(stopped bool, runnerCode int) int {
	if stopped {
		return stoppedAtLimit
	}
	switch runnerCode {
	case 100, 101, 104:
		return 0
	case 103:
		return 130
	case 0:
		return 1
	}
	if runnerCode > 100 && runnerCode <= 105 {
		return 1
	}
	return runnerCode
}

// guestUptimeMillis parses the first field of /proc/uptime (seconds since the kernel started).
func guestUptimeMillis(procUptime string) int64 {
	fields := strings.Fields(procUptime)
	if len(fields) == 0 {
		return -1
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || secs < 0 {
		return -1
	}
	return int64(secs * 1000)
}

// imageServiceStart is the hook a golden image provides to run its own service.
const imageServiceStart = "/etc/fc-service/start"

// startImageService runs the image's start hook, waits until the service port accepts a TCP
// connection on loopback, and prints the readiness line with the guest uptime at that moment.
// It returns false when the image has no hook, so the caller can fall back.
func startImageService(cfg guestConfig, hookPath string, wait time.Duration) bool {
	if _, err := os.Stat(hookPath); err != nil {
		return false
	}
	rawStart, _ := os.ReadFile("/proc/uptime")
	initMS := guestUptimeMillis(string(rawStart))
	cmd := exec.Command("/bin/sh", hookPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(),
		"FC_SERVICE="+cfg.Service,
		fmt.Sprintf("FC_PORT=%d", cfg.Port),
		"FC_IP="+cfg.IP,
		fmt.Sprintf("FC_SLOT=%d", cfg.Slot),
	)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "FC_SERVICE_ERROR service=%s start hook: %v\n", cfg.Service, err)
		return true
	}
	addr := fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			raw, _ := os.ReadFile("/proc/uptime")
			// init_ms is the guest uptime when the hook started: kernel boot plus this init's
			// setup. uptime_ms minus init_ms is how long the service itself took to accept.
			fmt.Printf("FC_SERVICE_READY service=%s engine=image addr=0.0.0.0:%d uptime_ms=%d init_ms=%d\n", cfg.Service, cfg.Port, guestUptimeMillis(string(raw)), initMS)
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "FC_SERVICE_ERROR service=%s port %d did not open within %s\n", cfg.Service, cfg.Port, wait)
	return true
}

func parseKernelCmdline(cmdline string) guestConfig {
	cfg := guestConfig{
		Slot:     1,
		Service:  "microvm-kernel",
		IP:       "172.16.1.10",
		Gateway:  "172.16.1.1",
		Port:     8443,
		CID:      116,
		Siblings: -1,
	}
	for _, tok := range strings.Fields(cmdline) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		switch k {
		case "fc.slot":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				cfg.Slot = n
			}
		case "fc.service":
			cfg.Service = v
		case "fc.ip":
			cfg.IP = v
		case "fc.gw":
			cfg.Gateway = v
		case "fc.port":
			if n, err := strconv.Atoi(v); err == nil {
				cfg.Port = n
			}
		case "fc.cid":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				cfg.CID = n
			}
		case "fc.siblings":
			if n, err := strconv.Atoi(v); err == nil {
				cfg.Siblings = n
			}
		case "fc.svc":
			cfg.Named = parseNamedSiblings(v)
		}
	}
	return cfg
}

func probeSiblings(slot int64) ([]string, bool) {
	client := &http.Client{Timeout: siblingProbeTimeout}
	var okList []string
	allOK := true

	httpTargets := []struct {
		name string
		url  string
	}{
		{"microvm-kernel", fmt.Sprintf("http://172.16.%d.10:8443/health", slot)},
		{"chain-node", fmt.Sprintf("http://172.16.%d.12:8545/health", slot)},
		{"api", fmt.Sprintf("http://172.16.%d.14:3937/health", slot)},
	}
	for _, t := range httpTargets {
		resp, err := client.Get(t.url)
		if err != nil {
			allOK = false
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			okList = append(okList, t.name)
		} else {
			allOK = false
		}
	}

	pgAddr := fmt.Sprintf("172.16.%d.11:55432", slot)
	conn, err := net.DialTimeout("tcp", pgAddr, siblingProbeTimeout)
	if err == nil {
		_ = conn.Close()
		okList = append(okList, "postgres")
	} else {
		allOK = false
	}
	return okList, allOK && len(okList) == 4
}

func tokenExistsOnDisk() bool {
	for _, p := range []string{"/root/.credentials", "/opt/actions-runner/.credentials", "/scratch/.credentials", "/tmp/jitconfig"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func findPostgresBinDir() string {
	for _, explicit := range []string{"/usr/bin/initdb", "/usr/local/bin/initdb"} {
		if _, err := os.Stat(explicit); err == nil {
			return filepath.Dir(explicit)
		}
	}
	if p, err := exec.LookPath("initdb"); err == nil && p != "" {
		return filepath.Dir(p)
	}
	matches, _ := filepath.Glob("/usr/lib/postgresql/*/bin")
	if len(matches) > 0 {
		return matches[len(matches)-1]
	}
	return ""
}

func parkGuestPID1() {
	for {
		time.Sleep(24 * time.Hour)
	}
}

func startRealOrStubPostgres(cfg guestConfig) {
	pgBin := findPostgresBinDir()
	if pgBin != "" {
		pgData := "/scratch/pgdata"
		_ = os.MkdirAll(pgData, 0o700)
		_ = exec.Command("chown", "-R", "postgres:postgres", "/scratch").Run()
		_ = exec.Command("mkdir", "-p", "/run/postgresql").Run()
		_ = exec.Command("chown", "-R", "postgres:postgres", "/run/postgresql").Run()
		initCmd := fmt.Sprintf("%s/initdb -D %s --auth=trust --no-locale --encoding=UTF8", pgBin, pgData)
		if err := exec.Command("su", "-s", "/bin/sh", "postgres", "-c", initCmd).Run(); err == nil {
			confPath := filepath.Join(pgData, "postgresql.conf")
			f, ferr := os.OpenFile(confPath, os.O_APPEND|os.O_WRONLY, 0o600)
			if ferr == nil {
				_, _ = fmt.Fprintf(f, "\nlisten_addresses = '*'\nport = %d\nfsync = off\nsynchronous_commit = off\nfull_page_writes = off\n", cfg.Port)
				_ = f.Close()
			}
			hbaPath := filepath.Join(pgData, "pg_hba.conf")
			_ = os.WriteFile(hbaPath, []byte("local all all trust\nhost all all 0.0.0.0/0 trust\nhost all all ::/0 trust\n"), 0o600)
			startCmd := fmt.Sprintf("%s/pg_ctl -D %s -l /scratch/postgres.log -w start", pgBin, pgData)
			if err := exec.Command("su", "-s", "/bin/sh", "postgres", "-c", startCmd).Run(); err == nil {
				setupSQL := fmt.Sprintf("%s/psql -h 127.0.0.1 -p %d -U postgres -c \"CREATE ROLE fcapp WITH SUPERUSER LOGIN PASSWORD 'fcapp';\" && %s/createdb -h 127.0.0.1 -p %d -U postgres -O fcapp fcapp && %s/createdb -h 127.0.0.1 -p %d -U postgres -O fcapp fcapp_test && %s/createdb -h 127.0.0.1 -p %d -U postgres app",
					pgBin, cfg.Port, pgBin, cfg.Port, pgBin, cfg.Port, pgBin, cfg.Port)
				_ = exec.Command("su", "-s", "/bin/sh", "postgres", "-c", setupSQL).Run()
				fmt.Printf("FC_SERVICE_READY service=postgres engine=postgresql addr=0.0.0.0:%d\n", cfg.Port)
				parkGuestPID1()
			} else if logBytes, lerr := os.ReadFile("/scratch/postgres.log"); lerr == nil {
				fmt.Fprintf(os.Stderr, "pg_ctl start failed: %v\n%s\n", err, string(logBytes))
			}
		} else {
			fmt.Fprintf(os.Stderr, "initdb failed: %v\n", err)
		}
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", cfg.Port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "postgres listen failed: %v\n", err)
		parkGuestPID1()
	}
	fmt.Printf("FC_SERVICE_READY service=postgres engine=stub addr=0.0.0.0:%d\n", cfg.Port)
	for {
		c, aerr := ln.Accept()
		if aerr != nil {
			continue
		}
		_, _ = c.Write([]byte("POSTGRES_MICROVM_READY\n"))
		_ = c.Close()
	}
}

func main() {
	_ = os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	if err := setupGuestOS(); err != nil {
		fmt.Fprintf(os.Stderr, "fc-guest-init setup warning: %v\n", err)
	}
	rawCmdline, _ := os.ReadFile("/proc/cmdline")
	cfg := parseKernelCmdline(string(rawCmdline))
	if err := configureGuestNetwork(cfg.IP, cfg.Gateway); err != nil {
		fmt.Fprintf(os.Stderr, "fc-guest-init net warning (%s gw=%s): %v\n", cfg.IP, cfg.Gateway, err)
	}

	fmt.Printf("FC_GUEST_BOOT service=%s slot=%d ip=%s gw=%s port=%d cid=%d\n",
		cfg.Service, cfg.Slot, cfg.IP, cfg.Gateway, cfg.Port, cfg.CID)

	switch cfg.Service {
	case "postgres":
		startRealOrStubPostgres(cfg)

	case "migrate":
		pgAddr := fmt.Sprintf("172.16.%d.11:55432", cfg.Slot)
		for attempt := 0; attempt < 150; attempt++ {
			c, err := net.DialTimeout("tcp", pgAddr, 500*time.Millisecond)
			if err == nil {
				_ = c.Close()
				fmt.Printf("FC_MIGRATE_DONE slot=%d postgres=%s\n", cfg.Slot, pgAddr)
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		parkGuestPID1()

	case "gh-runner":
		if _, err := os.Stat(imageWritableRoot); err == nil {
			if err := enterWritableRoot("/scratch/.root", "/mnt"); err != nil {
				fmt.Fprintf(os.Stderr, "FC_WRITABLE_ROOT_ERROR %v\n", err)
			} else {
				fmt.Printf("FC_WRITABLE_ROOT slot=%d\n", cfg.Slot)
			}
		}
		serveVsockJITRunner(cfg)

	default:
		if startImageService(cfg, imageServiceStart, 60*time.Second) {
			parkGuestPID1()
		}
		mux := http.NewServeMux()
		handler := func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  "ok",
				"service": cfg.Service,
				"slot":    cfg.Slot,
				"ip":      cfg.IP,
				"cid":     cfg.CID,
			})
		}
		mux.HandleFunc("/", handler)
		mux.HandleFunc("/health", handler)
		addr := fmt.Sprintf("0.0.0.0:%d", cfg.Port)
		fmt.Printf("FC_SERVICE_READY service=%s addr=%s\n", cfg.Service, addr)
		_ = http.ListenAndServe(addr, mux)
		parkGuestPID1()
	}
}

func serveVsockJITRunner(cfg guestConfig) {
	acceptFn, err := listenVsock(10443)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FC_VSOCK_ERROR: %v\n", err)
		parkGuestPID1()
	}
	fmt.Printf("FC_RUNNER_VSOCK_LISTENING cid=%d port=10443 ip=%s\n", cfg.CID, cfg.IP)
	for {
		rwc, aerr := acceptFn()
		if aerr != nil {
			continue
		}
		go handleVsockJITConn(cfg, rwc)
	}
}

func handleVsockJITConn(cfg guestConfig, rwc io.ReadWriteCloser) {
	line, err := bufio.NewReader(rwc).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		_ = rwc.Close()
		return
	}
	var payload guestwire.JITRunnerPayload
	if err := json.Unmarshal(line, &payload); err != nil {
		_ = rwc.Close()
		return
	}
	onDisk := tokenExistsOnDisk()
	var siblings []string
	allOK := true
	if cfg.Siblings == 0 {
		siblings = []string{"single-vm-runner"}
	} else if len(cfg.Named) > 0 {
		siblings, allOK = probeNamedSiblings(cfg.Named)
	} else {
		siblings, allOK = probeSiblings(cfg.Slot)
	}
	proof := guestwire.GuestJITExecutionProof{
		Slot:               cfg.Slot,
		JobID:              payload.JobID,
		Repo:               payload.Repo,
		RunnerName:         payload.RunnerName,
		Labels:             payload.Labels,
		GuestIP:            cfg.IP,
		GuestCID:           cfg.CID,
		VsockPort:          10443,
		Ephemeral:          payload.Ephemeral,
		TokenOnDisk:        onDisk,
		SiblingsVerified:   siblings,
		AllSiblingsHealthy: allOK,
	}
	raw, _ := json.Marshal(proof)
	_, _ = rwc.Write(append(raw, '\n'))
	_ = rwc.Close()
	fmt.Printf("FC_RUNNER_JIT_PROVED repo=%s runner=%s siblings=%d all_ok=%v token_on_disk=%v\n",
		payload.Repo, payload.RunnerName, len(siblings), allOK, onDisk)

	if payload.ExecCommand != "" {
		go executeEphemeralCommand(cfg, payload)
		return
	}
	if payload.EncodedJITConfig != "" && payload.EncodedJITConfig != "EPHEMERAL_VSOCK_RAM_ONLY_SMOKE_JIT_TOKEN" {
		if dir := actionsRunnerDir(runnerMountDir, "/opt/actions-runner"); dir != "" {
			go executeEphemeralActionsRunner(cfg, payload, dir)
		} else {
			fmt.Printf("FC_RUNNER_MISSING slot=%d job=%d\nFC_EXEC_EXIT code=127\n", cfg.Slot, payload.JobID)
		}
	}
}

// An image may ask two things of the runner's guest. The file imageWritableRoot asks for a system
// disk the job can change: the image stays read-only underneath and every change goes to the
// job's own drive. The program imageRunnerExec, when present, is started in place of the job's
// command, with that command as its arguments, so an image can start a daemon or change user first.
const (
	imageWritableRoot = "/etc/fc-runner/writable"
	imageRunnerExec   = "/etc/fc-runner/exec"
)

// jobCommand is the command that starts a job: argv itself, or the image's program given argv.
// stopIn is how long the runner may still run when it starts: the limit counts from the start of
// the guest's kernel. 0 is no limit; a limit that has passed leaves a moment.
func stopIn(afterSec, uptimeMS int64) time.Duration {
	if afterSec <= 0 {
		return 0
	}
	return max(time.Duration(afterSec)*time.Second-time.Duration(uptimeMS)*time.Millisecond, time.Second)
}

// runUntil runs the command in a process group of its own. After the given time, when not 0, it
// interrupts that group, as Ctrl-C does at a terminal, and says so. GitHub's runner then cancels
// the job, tells GitHub, and ends.
func runUntil(cmd *exec.Cmd, after time.Duration) (stopped bool, err error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if after <= 0 {
		return false, <-done
	}
	select {
	case err := <-done:
		return false, err
	case <-time.After(after):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		return true, <-done
	}
}

func jobCommand(hook string, argv ...string) *exec.Cmd {
	if info, err := os.Stat(hook); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
		argv = append([]string{hook}, argv...)
	}
	return exec.Command(argv[0], argv[1:]...)
}

func guestIsolatedEnv(slot int64) []string {
	return []string{
		"RUNNER_ALLOW_RUNASROOT=1",
		"DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1",
		"HOME=/scratch/home",
		"USER=root",
		"TMPDIR=/scratch/tmp",
		"GOROOT=/usr/local/go",
		"GOCACHE=/scratch/gocache",
		"GOPATH=/scratch/go",
		"GOMODCACHE=/scratch/go/pkg/mod",
		"GOTOOLCHAIN=auto",
		"DEBIAN_FRONTEND=noninteractive",
		"AWS_EC2_METADATA_DISABLED=true",
		fmt.Sprintf("FC_SLOT=%d", slot),
		fmt.Sprintf("FC_POSTGRES_HOST=172.16.%d.11", slot),
		"FC_POSTGRES_PORT=55432",
		fmt.Sprintf("FC_POSTGRES_URL=postgres://postgres:postgres@172.16.%d.11:55432/fcapp_test?sslmode=disable", slot),
		"PATH=/opt/fc-toolchain/bin:/usr/local/go/bin:/scratch/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
}

func prepareScratchCaches() {
	_ = os.MkdirAll("/scratch/work", 0o755)
	_ = os.MkdirAll("/scratch/tmp", 0o1777)
	_ = os.MkdirAll("/scratch/gocache", 0o755)
	if _, err := os.Stat("/opt/fc-toolchain/gocache"); err == nil {
		_ = mountOverlay("/opt/fc-toolchain/gocache", "/scratch/gocache-upper", "/scratch/gocache-work", "/scratch/gocache")
	}
	_ = os.MkdirAll("/scratch/go/pkg/mod", 0o755)
	if _, err := os.Stat("/opt/fc-toolchain/gomodcache"); err == nil {
		_ = mountOverlay("/opt/fc-toolchain/gomodcache", "/scratch/gomod-upper", "/scratch/gomod-work", "/scratch/go/pkg/mod")
	}
	_ = os.MkdirAll("/scratch/go/bin", 0o755)
	_ = os.MkdirAll("/scratch/home/.claude/tools", 0o755)
	if _, err := os.Stat("/opt/fc-toolchain/bin/fst-index"); err == nil {
		_ = os.Symlink("/opt/fc-toolchain/bin/fst-index", "/scratch/home/.claude/tools/fst-index")
	}
}

func executeEphemeralCommand(cfg guestConfig, payload guestwire.JITRunnerPayload) {
	prepareScratchCaches()
	workDir := "/scratch/workspace"
	if _, err := os.Stat(workDir); err != nil {
		_ = os.MkdirAll(workDir, 0o755)
	}
	shellBin := "/bin/bash"
	if _, err := os.Stat(shellBin); err != nil {
		shellBin = "/bin/sh"
	}
	fmt.Printf("\nFC_EXEC_BEGIN slot=%d job=%d\n", cfg.Slot, payload.JobID)
	cmd := jobCommand(imageRunnerExec, shellBin, "-c", payload.ExecCommand)
	cmd.Dir = workDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(guestIsolatedEnv(cfg.Slot),
		"GITHUB_ACTIONS=true",
		"CI=true",
		"GITHUB_REPOSITORY="+payload.Repo,
		"GITHUB_WORKSPACE="+workDir,
		"RUNNER_TEMP=/scratch/tmp",
	)
	cmd.Env = append(cmd.Env, namedSiblingEnv(cfg.Named)...)
	cmd.Env = jobEnv(cmd.Env)
	exitCode := 0
	if err := cmd.Run(); err != nil {
		exitCode = 1
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}
	syncGuestDisks()
	fmt.Printf("\nFC_EXEC_EXIT code=%d\n", exitCode)
	poweroffGuest()
}

func executeEphemeralActionsRunner(cfg guestConfig, payload guestwire.JITRunnerPayload, runnerDir string) {
	jitRoot := "/run/jit-runner"
	_ = mountTmpfs(jitRoot, "512m")
	mergedDir := filepath.Join(jitRoot, "runner")
	if err := mountOverlay(runnerDir, filepath.Join(jitRoot, "upper"), filepath.Join(jitRoot, "ovlwork"), mergedDir); err != nil {
		fmt.Fprintf(os.Stderr, "overlay mount fallback to cp: %v\n", err)
		_ = os.MkdirAll(mergedDir, 0o755)
		_ = exec.Command("cp", "-a", runnerDir+"/.", mergedDir+"/").Run()
	}
	prepareScratchCaches()
	_ = os.RemoveAll(filepath.Join(mergedDir, "_work"))
	_ = os.Symlink("/scratch/work", filepath.Join(mergedDir, "_work"))

	cmd := jobCommand(imageRunnerExec, filepath.Join(mergedDir, "bin", "Runner.Listener"), "run", "--jitconfig", payload.EncodedJITConfig)
	cmd.Dir = mergedDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// The runner passes its environment on to every step of the job.
	cmd.Env = append(guestIsolatedEnv(cfg.Slot), "ACTIONS_RUNNER_RETURN_JOB_RESULT_FOR_HOSTED=1")
	cmd.Env = append(cmd.Env, namedSiblingEnv(cfg.Named)...)
	cmd.Env = jobEnv(cmd.Env)
	fmt.Printf("FC_RUNNER_EXEC_START slot=%d job=%d runner=%s\n", cfg.Slot, payload.JobID, payload.RunnerName)
	rawUptime, _ := os.ReadFile("/proc/uptime")
	stopped, err := runUntil(cmd, stopIn(payload.StopAfterSec, guestUptimeMillis(string(rawUptime))))
	if stopped {
		fmt.Printf("FC_RUNNER_STOPPED_AT_LIMIT slot=%d job=%d after_sec=%d\n", cfg.Slot, payload.JobID, payload.StopAfterSec)
	}
	code := 126 // the runner could not be started
	if cmd.ProcessState != nil {
		code = endCode(stopped, cmd.ProcessState.ExitCode())
	}
	if code == 0 || code == 130 {
		err = nil
	}
	if diagMatches, _ := filepath.Glob(filepath.Join(mergedDir, "_diag", "*.log")); len(diagMatches) > 0 && err != nil {
		rawDiag, _ := os.ReadFile(diagMatches[len(diagMatches)-1])
		if len(rawDiag) > 2000 {
			rawDiag = rawDiag[len(rawDiag)-2000:]
		}
		fmt.Printf("FC_RUNNER_DIAG:\n%s\n", string(rawDiag))
	}
	syncGuestDisks()
	fmt.Printf("\nFC_EXEC_EXIT code=%d\n", code)
	fmt.Printf("FC_RUNNER_EXEC_DONE slot=%d job=%d err=%v\n", cfg.Slot, payload.JobID, err)
	poweroffGuest()
}

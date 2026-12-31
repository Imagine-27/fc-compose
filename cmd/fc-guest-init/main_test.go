package main

import (
	"bytes"
	"encoding/json"
	"go/parser"
	"go/token"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Imagine-27/fc-compose/pkg/guestwire"
)

// The guest init is built into every golden image. If it imported the host engine, any change
// to the engine would change every image's SHA-256, as the jailer work did on 2026-12-23.
func TestWithToolCacheReplacesTheScratchDefault(t *testing.T) {
	base := []string{"GOCACHE=/scratch/gocache", "GOMODCACHE=/scratch/go/pkg/mod", "HOME=/scratch/home", "PATH=/usr/bin"}
	if got := withToolCache(base, ""); len(got) != len(base) || got[0] != base[0] {
		t.Fatalf("an empty dir must leave the environment alone: %v", got)
	}
	got := withToolCache(base, "/run/cache")
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		"GOCACHE=/run/cache/go/build",
		"GOMODCACHE=/run/cache/go/mod",
		"CARGO_HOME=/run/cache/cargo",
		"RUSTUP_HOME=/run/cache/rustup",
		"NPM_CONFIG_CACHE=/run/cache/npm",
		"PIP_CACHE_DIR=/run/cache/pip",
		"OPAMROOT=/run/cache/opam",
		"CCACHE_DIR=/run/cache/ccache",
		"HOME=/scratch/home",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "GOCACHE=/scratch") || strings.Contains(joined, "GOMODCACHE=/scratch") {
		t.Fatalf("the scratch default remained:\n%s", joined)
	}
}

func TestGuestInitImportsOnlyTheWireFormat(t *testing.T) {
	const module = "github.com/Imagine-27/fc-compose/"
	for dir, allowed := range map[string]string{".": module + "pkg/guestwire", "../../pkg/guestwire": ""} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no Go files in %s: %v", dir, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range parsed.Imports {
				path, _ := strconv.Unquote(imp.Path.Value)
				if strings.HasPrefix(path, module) && path != allowed {
					t.Errorf("%s imports %s", f, path)
				}
			}
		}
	}
}

type memVsockConn struct {
	in  *bytes.Buffer
	out *bytes.Buffer
}

func (m *memVsockConn) Read(p []byte) (int, error)  { return m.in.Read(p) }
func (m *memVsockConn) Write(p []byte) (int, error) { return m.out.Write(p) }
func (m *memVsockConn) Close() error                { return nil }

func TestParseKernelCmdlineAndVsockHandler(t *testing.T) {
	siblingProbeTimeout = 20 * time.Millisecond
	cfg := parseKernelCmdline("console=ttyS0 fc.slot=3 fc.service=gh-runner fc.ip=172.16.3.21 fc.gw=172.16.3.1 fc.port=10443 fc.cid=159")
	if cfg.Slot != 3 || cfg.Service != "gh-runner" || cfg.IP != "172.16.3.21" || cfg.Port != 10443 || cfg.CID != 159 {
		t.Fatalf("unexpected parsed cmdline: %+v", cfg)
	}

	payload := guestwire.JITRunnerPayload{
		Slot:             3,
		JobID:            9901,
		Repo:             "Imagine-27/fc-compose",
		RunnerName:       "fc-graviton-s03-job-9901",
		Labels:           []string{"self-hosted", "fc-compose-ci"},
		EncodedJITConfig: "EPHEMERAL_VSOCK_RAM_ONLY_SMOKE_JIT_TOKEN",
		Ephemeral:        true,
	}
	raw, _ := json.Marshal(payload)
	conn := &memVsockConn{
		in:  bytes.NewBuffer(append(raw, '\n')),
		out: &bytes.Buffer{},
	}
	handleVsockJITConn(cfg, conn)
	if !strings.Contains(conn.out.String(), `"runner_name":"fc-graviton-s03-job-9901"`) {
		t.Fatalf("expected GuestJITExecutionProof JSON reply, got: %s", conn.out.String())
	}

	// Verify single-VM runner mode (fc.siblings=0) reports all_siblings_healthy=true without HTTP probes
	singleCfg := parseKernelCmdline("console=ttyS0 fc.slot=4 fc.service=gh-runner fc.ip=172.16.4.21 fc.gw=172.16.4.1 fc.port=0 fc.cid=175 fc.siblings=0")
	if singleCfg.Siblings != 0 {
		t.Fatalf("expected fc.siblings=0, got %d", singleCfg.Siblings)
	}
	conn2 := &memVsockConn{
		in:  bytes.NewBuffer(append(raw, '\n')),
		out: &bytes.Buffer{},
	}
	handleVsockJITConn(singleCfg, conn2)
	if !strings.Contains(conn2.out.String(), `"all_siblings_healthy":true`) || !strings.Contains(conn2.out.String(), `"single-vm-runner"`) {
		t.Fatalf("expected single-vm-runner healthy proof, got: %s", conn2.out.String())
	}

	// Error branches on empty/malformed vsock payload + helper lookups
	handleVsockJITConn(singleCfg, &memVsockConn{in: &bytes.Buffer{}, out: &bytes.Buffer{}})
	handleVsockJITConn(singleCfg, &memVsockConn{in: bytes.NewBufferString("{bad\n"), out: &bytes.Buffer{}})
	_ = tokenExistsOnDisk()
	_ = findPostgresBinDir()
}

func TestNamedSiblingsImageServiceAndUptime(t *testing.T) {
	siblingProbeTimeout = 50 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			_ = c.Close()
		}
	}()
	up := ln.Addr().String()
	_, upPort, _ := net.SplitHostPort(up)

	cfg := parseKernelCmdline("fc.slot=4 fc.service=gh-runner fc.ip=172.16.4.21 fc.siblings=2 fc.svc=postgres16@" + up + ",valkey-8@127.0.0.1:1,junk,@x:1,bad@nohostport")
	if len(cfg.Named) != 2 || cfg.Named[0].Name != "postgres16" || cfg.Named[1].Addr != "127.0.0.1:1" {
		t.Fatalf("unexpected named siblings: %+v", cfg.Named)
	}
	okList, all := probeNamedSiblings(cfg.Named)
	if all || len(okList) != 1 || okList[0] != "postgres16" {
		t.Fatalf("probeNamedSiblings = %v all=%v", okList, all)
	}
	if okList, all = probeNamedSiblings(cfg.Named[:1]); !all || len(okList) != 1 {
		t.Fatalf("a reachable sibling must verify: %v %v", okList, all)
	}
	env := namedSiblingEnv(cfg.Named)
	if len(env) != 2 || env[0] != "FC_SVC_POSTGRES16="+up || env[1] != "FC_SVC_VALKEY_8=127.0.0.1:1" {
		t.Fatalf("namedSiblingEnv = %v", env)
	}

	// The runner's proof names the siblings it reached and fails when one is down.
	raw, _ := json.Marshal(guestwire.JITRunnerPayload{Slot: 4, JobID: 1, Repo: "Imagine-27/fc-compose", RunnerName: "r", Ephemeral: true})
	conn := &memVsockConn{in: bytes.NewBuffer(append(raw, '\n')), out: &bytes.Buffer{}}
	handleVsockJITConn(cfg, conn)
	if !strings.Contains(conn.out.String(), `"all_siblings_healthy":false`) || !strings.Contains(conn.out.String(), `"postgres16"`) {
		t.Fatalf("expected an unhealthy named-sibling proof, got %s", conn.out.String())
	}

	for in, want := range map[string]int64{"0.31 0.02\n": 310, "12.5 1": 12500, "": -1, "x y": -1, "-1 0": -1} {
		if got := guestUptimeMillis(in); got != want {
			t.Fatalf("guestUptimeMillis(%q) = %d, want %d", in, got, want)
		}
	}
	if got := cacheEnv("/definitely/not/mounted"); got != nil {
		t.Fatalf("cacheEnv without a mount = %v", got)
	}

	// No hook in the image: fall back. A hook whose port opens: ready. A hook whose port never
	// opens: handled, with an error line, after the wait.
	dir := t.TempDir()
	port, _ := strconv.Atoi(upPort)
	svc := guestConfig{Service: "valkey8", Port: port, IP: "172.16.4.11", Slot: 4}
	if startImageService(svc, filepath.Join(dir, "missing"), time.Second) {
		t.Fatal("an image without a start hook must fall back")
	}
	hook := filepath.Join(dir, "start")
	if err := os.WriteFile(hook, []byte("exit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !startImageService(svc, hook, 2*time.Second) {
		t.Fatal("a start hook with an open port must be handled")
	}
	svc.Port = 1
	if !startImageService(svc, hook, 30*time.Millisecond) {
		t.Fatal("a start hook whose port never opens is still handled")
	}
}

func TestActionsRunnerDriveAndJobResult(t *testing.T) {
	for in, want := range map[string]string{
		"console=ttyS0 fc.runner=vdc fc.slot=1": "/dev/vdc",
		"fc.runner=vdd":                         "/dev/vdd",
		"fc.slot=1":                             "",
		"fc.runner=vda":                         "", // the root and scratch drives are never the runner
		"fc.runner=vdb":                         "",
		"fc.runner=../x":                        "",
	} {
		if got := runnerDevice(in); got != want {
			t.Errorf("runnerDevice(%q) = %q, want %q", in, got, want)
		}
	}

	empty, full := t.TempDir(), t.TempDir()
	if got := actionsRunnerDir(empty); got != "" {
		t.Errorf("no runner: got %q", got)
	}
	_ = os.MkdirAll(filepath.Join(full, "bin"), 0o755)
	_ = os.WriteFile(filepath.Join(full, "bin", "Runner.Listener"), nil, 0o755)
	if got := actionsRunnerDir(empty, full); got != full {
		t.Errorf("actionsRunnerDir = %q, want %q", got, full)
	}

	for runner, want := range map[int]int{
		100: 0, 101: 0, 104: 0, // succeeded, succeeded with issues, skipped
		102: 1, 105: 1, // failed, abandoned
		103: 130, // canceled
		0:   1,   // the runner ended without running the job
		1:   1, 3: 3, 106: 106,
	} {
		if got := jobExitCode(runner); got != want {
			t.Errorf("jobExitCode(%d) = %d, want %d", runner, got, want)
		}
	}
}

// The guest interrupts the runner's whole process group at the limit, as Ctrl-C does, and a
// runner that ends by itself is left alone. The limit counts from the start of the kernel.
func TestRunnerIsInterruptedAtItsLimit(t *testing.T) {
	for _, c := range []struct {
		afterSec, uptimeMS int64
		want               time.Duration
	}{{0, 5000, 0}, {-1, 0, 0}, {60, 5000, 55 * time.Second}, {60, 60000, time.Second}, {60, 90000, time.Second}} {
		if got := stopIn(c.afterSec, c.uptimeMS); got != c.want {
			t.Errorf("stopIn(%d, %d) = %s, want %s", c.afterSec, c.uptimeMS, got, c.want)
		}
	}
	// A job stopped at its limit ends with the host's own code for that, whatever the runner said.
	for _, runner := range []int{0, 100, 102, 103, 1} {
		if got := endCode(true, runner); got != stoppedAtLimit {
			t.Errorf("endCode(true, %d) = %d, want %d", runner, got, stoppedAtLimit)
		}
		if got := endCode(false, runner); got != jobExitCode(runner) {
			t.Errorf("endCode(false, %d) = %d, want %d", runner, got, jobExitCode(runner))
		}
	}
	// A child of the command gets the interrupt too, and says so before the command ends.
	said := filepath.Join(t.TempDir(), "said")
	long := exec.Command("/bin/sh", "-c", "trap 'echo interrupted > "+said+"; exit 3' INT; sleep 30 & wait")
	began := time.Now()
	stopped, err := runUntil(long, 300*time.Millisecond)
	if !stopped || err == nil || long.ProcessState.ExitCode() != 3 || time.Since(began) > 10*time.Second {
		t.Errorf("stopped=%v err=%v code=%d after %s", stopped, err, long.ProcessState.ExitCode(), time.Since(began))
	}
	if raw, _ := os.ReadFile(said); strings.TrimSpace(string(raw)) != "interrupted" {
		t.Errorf("the command was not interrupted: %q", raw)
	}
	for _, after := range []time.Duration{0, time.Minute} {
		if stopped, err := runUntil(exec.Command("/bin/sh", "-c", "exit 0"), after); stopped || err != nil {
			t.Errorf("a command that ends by itself, limit %s: stopped=%v err=%v", after, stopped, err)
		}
	}
	if stopped, err := runUntil(exec.Command("/nowhere/runner"), time.Minute); stopped || err == nil {
		t.Errorf("a runner that is not there: stopped=%v err=%v", stopped, err)
	}
}

func TestJobCommandGoesThroughTheImagesProgram(t *testing.T) {
	hook := filepath.Join(t.TempDir(), "exec")
	if got := jobCommand(hook, "/bin/sh", "-c", "true").Args; strings.Join(got, " ") != "/bin/sh -c true" {
		t.Fatalf("without a program: %q", got)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := jobCommand(hook, "/bin/sh").Args; got[0] != "/bin/sh" {
		t.Fatalf("a file that cannot be run was used: %q", got)
	}
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := jobCommand(hook, "/bin/sh", "-c", "a b"); got.Path != hook || strings.Join(got.Args[1:], "|") != "/bin/sh|-c|a b" {
		t.Fatalf("with a program: %q %q", got.Path, got.Args)
	}
}

package fccompose

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeRunner struct {
	paths     map[string]string
	alive     map[int]bool
	killed    []int
	startPID  int
	startErr  error
	killErr   error
	runOutput string
	runErr    error
}

func (f *fakeRunner) LookPath(file string) (string, error) {
	if p, ok := f.paths[file]; ok {
		return p, nil
	}
	return "", errors.New("not found")
}

func (f *fakeRunner) StartDetached(name string, args []string, logPath string, env []string) (int, error) {
	if f.startErr != nil {
		return 0, f.startErr
	}
	_ = os.WriteFile(logPath, []byte("SGYAL-OS v1.7 booted\nsgyal-el1# "), 0o644)
	if f.alive == nil {
		f.alive = map[int]bool{}
	}
	f.alive[f.startPID] = true
	return f.startPID, nil
}

func (f *fakeRunner) RunOutput(ctx context.Context, name string, args []string) (string, error) {
	return f.runOutput, f.runErr
}

func (f *fakeRunner) ProcessAlive(pid int) bool { return f.alive[pid] }

func (f *fakeRunner) KillProcess(pid int) error {
	if f.killErr != nil {
		return f.killErr
	}
	f.killed = append(f.killed, pid)
	delete(f.alive, pid)
	return nil
}

func makeFakeKernelDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	arm := make([]byte, 128)
	copy(arm[56:60], []byte{'A', 'R', 'M', 0x64})
	if err := os.WriteFile(filepath.Join(dir, "sgyal-os-arm64.Image"), arm, 0o644); err != nil {
		t.Fatal(err)
	}
	amd := append([]byte{0x7f, 'E', 'L', 'F', 0, 0, 0, 0}, []byte("XEN_ELFNOTE_PHYS32_ENTRY Xen")...)
	if err := os.WriteFile(filepath.Join(dir, "sgyal-os-amd64.elf"), amd, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLiftedLifecycleInvariants(t *testing.T) {
	if !VmConfigValid(2, 512, 3) || VmConfigValid(0, 512, 3) || VmConfigValid(2, 64, 3) || VmConfigValid(2, 512, 2) {
		t.Fatal("unexpected VmConfigValid result")
	}
	if !KernelHeaderValid(0, true, false) || !KernelHeaderValid(1, false, true) || KernelHeaderValid(0, false, true) {
		t.Fatal("unexpected KernelHeaderValid result")
	}
	if !TransitionAllowed(0, 1) || !TransitionAllowed(1, 2) || !TransitionAllowed(2, 3) || !TransitionAllowed(3, 0) || !TransitionAllowed(4, 0) || TransitionAllowed(0, 2) {
		t.Fatal("unexpected TransitionAllowed result")
	}
	if !ZeroCloudSafe(false, false, true) || ZeroCloudSafe(true, false, true) || ZeroCloudSafe(false, true, true) {
		t.Fatal("unexpected ZeroCloudSafe result")
	}
	if !CanStartServices(true, true, true) || CanStartServices(true, false, true) {
		t.Fatal("unexpected CanStartServices result")
	}
	for st, want := range map[State]string{
		StateStopped: "stopped", StateStarting: "starting", StateRunning: "running",
		StateStopping: "stopping", StateFailed: "failed", State(99): "unknown",
	} {
		if st.String() != want {
			t.Fatalf("state %d: got %q want %q", st, st.String(), want)
		}
	}
	if ArchCode(ArchARM64) != 0 || ArchCode(ArchAMD64) != 1 || ArchCode("riscv") != -1 {
		t.Fatal("unexpected ArchCode")
	}
	if DefaultConfig(t.TempDir()).KernelPath("mips") != "" {
		t.Fatal("expected empty path for unknown arch")
	}
}

func TestManifestAndValidation(t *testing.T) {
	kdir := makeFakeKernelDir(t)
	bdir := filepath.Join(t.TempDir(), "fc")
	cfg := Config{KernelDir: kdir, BuildDir: bdir, Arch: ArchARM64, VCPU: 2, MemMiB: 512, GuestCID: 3, VsockPath: filepath.Join(bdir, "v.sock"), PostgresDataMode: "persistent"}
	m, err := PrepareManifest(cfg)
	if err != nil || len(m.Kernels) != 2 || !m.ZeroCloud {
		t.Fatalf("PrepareManifest arm64 failed: %+v err=%v", m, err)
	}
	cfg.Arch = ArchAMD64
	if _, err := PrepareManifest(cfg); err != nil {
		t.Fatalf("PrepareManifest amd64 failed: %v", err)
	}
	for _, bad := range []Config{
		{Arch: "bad", VCPU: 2, MemMiB: 512, GuestCID: 3, PostgresDataMode: "persistent", BuildDir: bdir},
		{Arch: ArchARM64, VCPU: 0, MemMiB: 512, GuestCID: 3, PostgresDataMode: "persistent", BuildDir: bdir},
		{Arch: ArchARM64, VCPU: 2, MemMiB: 512, GuestCID: 3, PostgresDataMode: "persistent", BuildDir: bdir, IsProd: true},
		{Arch: ArchARM64, VCPU: 2, MemMiB: 512, GuestCID: 3, PostgresDataMode: "bad", BuildDir: bdir},
		{Arch: ArchARM64, VCPU: 2, MemMiB: 512, GuestCID: 3, PostgresDataMode: "persistent", BuildDir: ""},
	} {
		if _, err := PrepareManifest(bad); err == nil {
			t.Fatalf("expected error for bad config %+v", bad)
		}
	}
	badFile := filepath.Join(t.TempDir(), "bad.img")
	_ = os.WriteFile(badFile, make([]byte, 80), 0o644)
	if _, err := VerifyKernelImage(ArchARM64, badFile); err == nil {
		t.Fatal("expected bad header error")
	}
	if _, err := VerifyKernelImage("bad", badFile); err == nil {
		t.Fatal("expected bad arch error")
	}
	if _, err := VerifyKernelImage(ArchARM64, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected missing file error")
	}

	// PrepareManifest stages a virtiofs-hosted read-only .ext4 rootfs onto local host disk (#19)
	vfsDir := filepath.Join(t.TempDir(), "vfs")
	localDir := filepath.Join(t.TempDir(), "local-stage")
	_ = os.MkdirAll(vfsDir, 0o755)
	vfsRootfs := filepath.Join(vfsDir, "alpine.ext4")
	_ = os.WriteFile(vfsRootfs, []byte("EXT4-ALPINE-ROOT"), 0o644)
	cfgWithRootfs := Config{
		KernelDir:          kdir,
		BuildDir:           bdir,
		RootfsPath:         vfsRootfs,
		LocalDriveStageDir: localDir,
		ProcMounts:         "/dev/nvme0n1 / ext4 rw 0 0\nhost " + vfsDir + " virtiofs rw 0 0\n",
		Arch:               ArchARM64,
		VCPU:               2,
		MemMiB:             512,
		GuestCID:           3,
		VsockPath:          filepath.Join(bdir, "v.sock"),
		PostgresDataMode:   "persistent",
	}
	mRoot, err := PrepareManifest(cfgWithRootfs)
	if err != nil || !strings.HasPrefix(mRoot.RootfsPath, localDir) {
		t.Fatalf("PrepareManifest local .ext4 staging failed: rootfs=%q err=%v", mRoot.RootfsPath, err)
	}
	cfgBadRootfs := cfgWithRootfs
	cfgBadRootfs.RootfsPath = filepath.Join(vfsDir, "missing.ext4")
	if _, err := PrepareManifest(cfgBadRootfs); err == nil {
		t.Fatal("expected missing RootfsPath error in PrepareManifest")
	}
}

func TestOrchestratorAndExecRunner(t *testing.T) {
	kdir := makeFakeKernelDir(t)
	bdir := filepath.Join(t.TempDir(), "fc")
	cfg := Config{KernelDir: kdir, BuildDir: bdir, Arch: ArchARM64, VCPU: 2, MemMiB: 512, GuestCID: 3, VsockPath: filepath.Join(bdir, "v.sock"), PostgresDataMode: "ephemeral"}
	fr := &fakeRunner{paths: map[string]string{"qemu-system-aarch64": "/bin/q"}, startPID: 4242, runOutput: "SGYAL-OS v1.7\n"}
	orch := &Orchestrator{Cfg: cfg, Runner: fr, GoOS: "darwin", KVM: func() bool { return false }}

	if st, err := orch.Status(); err != nil || st.State != StateStopped {
		t.Fatalf("initial status: %+v err=%v", st, err)
	}
	if logs, err := orch.Logs(); err != nil || logs != "" {
		t.Fatalf("initial logs: %q err=%v", logs, err)
	}
	st, err := orch.Up()
	if err != nil || st.State != StateRunning || st.PID != 4242 {
		t.Fatalf("Up failed: %+v err=%v", st, err)
	}
	if st2, err := orch.Up(); err != nil || st2.PID != 4242 {
		t.Fatalf("idempotent Up failed: %+v err=%v", st2, err)
	}
	if logs, err := orch.Logs(); err != nil || !strings.Contains(logs, "SGYAL-OS") {
		t.Fatalf("Logs failed: %q err=%v", logs, err)
	}
	if rep, err := orch.Smoke(context.Background()); err != nil || !rep.Passed {
		t.Fatalf("Smoke failed: %+v err=%v", rep, err)
	}
	if st, err := orch.Down(); err != nil || st.State != StateStopped {
		t.Fatalf("Down failed: %+v err=%v", st, err)
	}
	fr.alive = map[int]bool{}
	_ = orch.saveState(RuntimeState{State: StateRunning, PID: 9999, Arch: ArchARM64})
	if st, err := orch.Status(); err != nil || st.State != StateStopped {
		t.Fatalf("dead PID reset failed: %+v err=%v", st, err)
	}
	hpFile := filepath.Join(t.TempDir(), "halt_poll_ns")
	_ = os.WriteFile(hpFile, []byte("200000\n"), 0o644)
	orchLin := &Orchestrator{Cfg: cfg, Runner: &fakeRunner{paths: map[string]string{"firecracker": "/usr/bin/firecracker"}, startPID: 7171}, GoOS: "linux", HaltPollPath: hpFile, KVM: func() bool { return true }}
	if mode, _, err := orchLin.DetectRuntime(); err != nil || mode != RuntimeFirecrackerKVM {
		t.Fatalf("Linux KVM detect failed: %s err=%v", mode, err)
	}
	if stLin, err := orchLin.Up(); err != nil || !stLin.KVMHaltPollZeroed {
		t.Fatalf("expected Linux KVM Orchestrator.Up to clamp halt_poll_ns=0: st=%+v err=%v", stLin, err)
	}
	if rawHP, _ := os.ReadFile(hpFile); strings.TrimSpace(string(rawHP)) != "0" {
		t.Fatalf("expected halt_poll_ns=0 on disk, got %q", string(rawHP))
	}
	if args := orchLin.BuildLaunchArgs(RuntimeFirecrackerKVM, BuildManifest{VMConfigPath: "/tmp/vm.json"}); len(args) != 3 {
		t.Fatalf("unexpected firecracker args: %v", args)
	}
	cfgAMD := cfg
	cfgAMD.Arch = ArchAMD64
	orchAMD := &Orchestrator{Cfg: cfgAMD, Runner: &fakeRunner{paths: map[string]string{"qemu-system-x86_64": "/bin/q"}}, GoOS: "darwin"}
	if mode, _, err := orchAMD.DetectRuntime(); err != nil || mode != RuntimeQEMUAMD64 {
		t.Fatalf("amd64 detect failed: %s err=%v", mode, err)
	}
	if args := orchAMD.BuildLaunchArgs(RuntimeQEMUAMD64, BuildManifest{MemMiB: 256, Kernels: []KernelArtifact{{Path: "/k.elf"}}}); len(args) < 4 {
		t.Fatalf("unexpected amd64 args: %v", args)
	}

	fr.runOutput = "none"
	if _, err := orch.Smoke(context.Background()); err == nil {
		t.Fatal("expected smoke marker error")
	}
	fr.startErr = errors.New("fail")
	if _, err := orch.Up(); err == nil {
		t.Fatal("expected Up start error")
	}

	r := ExecRunner{}
	if _, err := r.LookPath("sh"); err != nil {
		t.Fatal(err)
	}
	if out, err := r.RunOutput(context.Background(), "sh", []string{"-c", "echo ok"}); err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("RunOutput: %q err=%v", out, err)
	}
	lp := filepath.Join(t.TempDir(), "p.log")
	pid, err := r.StartDetached("sh", []string{"-c", "sleep 2"}, lp, []string{"A=1"})
	if err != nil || !r.ProcessAlive(pid) {
		t.Fatalf("StartDetached/ProcessAlive failed: pid=%d err=%v", pid, err)
	}
	_ = r.KillProcess(pid)
	_ = r.KillProcess(0)
	if r.ProcessAlive(0) {
		t.Fatal("pid 0 alive")
	}
	if _, err := r.StartDetached("/no/such/bin", nil, lp, nil); err == nil {
		t.Fatal("expected StartDetached missing bin error")
	}
	if _, err := r.StartDetached("sh", nil, filepath.Join(t.TempDir(), "missing", "p.log"), nil); err == nil {
		t.Fatal("expected StartDetached bad log error")
	}
	realOrch := NewOrchestrator(DefaultConfig(t.TempDir()))
	_ = realOrch.KVM()
}

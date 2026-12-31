package fccompose

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Imagine-27/fc-compose/pkg/guestwire"
)

// GuestJITExecutionProof is returned in RAM over virtio-vsock port 10443 by the ephemeral gh-runner microVM (#2, #3).
type GuestJITExecutionProof = guestwire.GuestJITExecutionProof

// KVMHaltPollParamPath is the Linux host KVM module parameter controlling vCPU halt-polling spin duration (#19).
const KVMHaltPollParamPath = "/sys/module/kvm/parameters/halt_poll_ns"

// ClampKVMHaltPoll sets Linux host /sys/module/kvm/parameters/halt_poll_ns to 0 so idle microVMs
// enter true KVM HLT/WFI sleep immediately (34x idle CPU reduction across multi-VM slots, #19).
// When paramPath does not exist (e.g. non-KVM dev hosts), it returns (false, nil).
func ClampKVMHaltPoll(paramPath string) (bool, error) {
	p := strings.TrimSpace(paramPath)
	if p == "" {
		p = KVMHaltPollParamPath
	}
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("fccompose: read %s: %w", p, err)
	}
	if strings.TrimSpace(string(raw)) == "0" {
		return true, nil
	}
	if err := os.WriteFile(p, []byte("0\n"), 0o644); err != nil {
		return false, fmt.Errorf("fccompose: clamp %s to 0: %w", p, err)
	}
	return true, nil
}

// ReadHostProcMounts reads /proc/mounts best-effort on Linux hosts.
func ReadHostProcMounts() string {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return ""
	}
	return string(raw)
}

// IsSharedOrNetworkFSType reports whether fsType is a host-shared FUSE/virtiofs or network filesystem
// unsuitable for direct Firecracker .ext4 block backing (#19).
func IsSharedOrNetworkFSType(fsType string) bool {
	ft := strings.ToLower(strings.TrimSpace(fsType))
	switch ft {
	case "virtiofs", "9p", "nfs", "nfs4", "cifs", "smb", "smbfs", "efs", "lustre", "glusterfs", "sshfs", "vboxsf":
		return true
	}
	return ft == "fuse" || strings.HasPrefix(ft, "fuse.")
}

// MountFSTypeForPath resolves the backing filesystem type for targetPath from /proc/mounts text
// using longest-mountpoint-prefix matching (#19).
func MountFSTypeForPath(targetPath, procMounts string) string {
	if strings.TrimSpace(targetPath) == "" || strings.TrimSpace(procMounts) == "" {
		return ""
	}
	cleanTarget := filepath.Clean(targetPath)
	bestLen := -1
	bestFS := ""
	for _, line := range strings.Split(procMounts, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		mp := filepath.Clean(strings.ReplaceAll(fields[1], `\040`, " "))
		fsType := fields[2]
		match := mp == "/" && strings.HasPrefix(cleanTarget, "/")
		if !match {
			match = cleanTarget == mp || strings.HasPrefix(cleanTarget, mp+string(filepath.Separator))
		}
		if match && len(mp) > bestLen {
			bestLen = len(mp)
			bestFS = fsType
		}
	}
	return bestFS
}

// ValidateReadOnlyExt4Drive verifies that path is a non-empty regular .ext4 image file (#19).
func ValidateReadOnlyExt4Drive(path string) (os.FileInfo, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return nil, errors.New("fccompose: empty .ext4 drive path")
	}
	if !strings.HasSuffix(strings.ToLower(p), ".ext4") {
		return nil, fmt.Errorf("fccompose: read-only drive %s must carry .ext4 extension", p)
	}
	info, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, fmt.Errorf("fccompose: read-only drive %s must be a non-empty regular .ext4 file", p)
	}
	return info, nil
}

// StageReadOnlyExt4Local validates a read-only .ext4 drive and stages it onto guest/host-local
// NVMe/ext4 storage whenever the source path resides on virtiofs, 9p, FUSE, or network mounts (#19).
func StageReadOnlyExt4Local(srcPath, stageDir, procMounts string) (string, bool, error) {
	info, err := ValidateReadOnlyExt4Drive(srcPath)
	if err != nil {
		return "", false, err
	}
	srcFS := MountFSTypeForPath(srcPath, procMounts)
	if !IsSharedOrNetworkFSType(srcFS) {
		return srcPath, false, nil
	}
	cleanStage := strings.TrimSpace(stageDir)
	if cleanStage == "" {
		return "", false, fmt.Errorf("fccompose: read-only drive %s is on %s and requires a local staging directory", srcPath, srcFS)
	}
	stageFS := MountFSTypeForPath(cleanStage, procMounts)
	if IsSharedOrNetworkFSType(stageFS) {
		return "", false, fmt.Errorf("fccompose: local staging directory %s cannot reside on shared/network filesystem %s", cleanStage, stageFS)
	}
	if err := os.MkdirAll(cleanStage, 0o755); err != nil {
		return "", false, fmt.Errorf("fccompose: create local drive staging dir %s: %w", cleanStage, err)
	}
	_ = os.WriteFile(filepath.Join(cleanStage, ".metadata_never_index"), nil, 0o644)

	stem := strings.TrimSuffix(filepath.Base(srcPath), filepath.Ext(srcPath))
	dstPath := filepath.Join(cleanStage, fmt.Sprintf("%s-%d-%d.ext4", stem, info.Size(), info.ModTime().UTC().UnixNano()))
	if dstInfo, statErr := os.Stat(dstPath); statErr == nil && dstInfo.Mode().IsRegular() && dstInfo.Size() == info.Size() {
		return dstPath, true, nil
	}

	in, err := os.Open(srcPath)
	if err != nil {
		return "", false, fmt.Errorf("fccompose: open %s for local staging: %w", srcPath, err)
	}
	defer func() { _ = in.Close() }()

	tmpFile, err := os.CreateTemp(cleanStage, stem+"-*.ext4.tmp")
	if err != nil {
		return "", false, fmt.Errorf("fccompose: create temp staged .ext4 in %s: %w", cleanStage, err)
	}
	tmpPath := tmpFile.Name()
	if _, err := io.Copy(tmpFile, in); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", false, fmt.Errorf("fccompose: stage %s to local disk: %w", srcPath, err)
	}
	_ = tmpFile.Chmod(0o444)
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", false, err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", false, fmt.Errorf("fccompose: commit staged drive %s: %w", dstPath, err)
	}
	return dstPath, true, nil
}

// HostCommandRunner abstracts host network/VMM commands (ip, iptables, firecracker) for deterministic testing.
type HostCommandRunner interface {
	Run(ctx context.Context, name string, args ...string) error
	StartDaemon(ctx context.Context, logPath string, name string, args ...string) (int, func() error, error)
}

// ExecHostCommandRunner executes real Linux KVM ip/iptables/firecracker binaries.
type ExecHostCommandRunner struct{}

func (ExecHostCommandRunner) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (ExecHostCommandRunner) StartDaemon(_ context.Context, logPath string, name string, args ...string) (int, func() error, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, nil, err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, nil, err
	}
	cmd := exec.Command(name, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return 0, nil, err
	}
	pid := cmd.Process.Pid
	stopFn := func() error {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		_ = logFile.Close()
		return nil
	}
	return pid, stopFn, nil
}

type runningSlotVM struct {
	node   CISlotNode
	pid    int
	log    string
	stopFn func() error
	seen   bool // the kernel's record showed the VMM running when it was started
}

// KVMFirecrackerSlotBackend boots real multi-microVM CI job slots on Linux /dev/kvm (#1, #2, #3).
type KVMFirecrackerSlotBackend struct {
	FirecrackerBin string
	KernelPath     string
	VCPU           int64
	MemMiB         int64
	ScratchSizeMiB int64
	ExportDir      string
	// CacheDrivePath is attached read-write to the runner as a third drive (guest: /run/cache).
	CacheDrivePath string
	// LangDrivePath is a plain language-cache disk. It is attached as that same third
	// drive when CacheDrivePath is empty.
	LangDrivePath string
	// RunnerDrivePath is an ext4 image of GitHub's Actions runner, attached read-only for
	// RunCIActionsJob (guest: /run/actions-runner).
	RunnerDrivePath string
	// JobWait, when set, stops an Actions runner that GitHub has given no job for this long.
	JobWait time.Duration
	// MaxConsoleBytes stops a job whose console output would fill the host's disk (0 = 256 MiB).
	MaxConsoleBytes int64
	// DenyTCPPorts are destination ports no guest of the slot may open a connection to.
	DenyTCPPorts []int
	// HaltPollPath overrides /sys/module/kvm/parameters/halt_poll_ns for zero-spin KVM halt-poll clamping (#19).
	HaltPollPath string
	// LocalDriveStageDir overrides where read-only .ext4 drives on virtiofs/network mounts are staged locally (#19).
	LocalDriveStageDir string
	// ProcMounts returns /proc/mounts contents for shared/virtiofs mount detection (#19).
	ProcMounts func() string
	// Jail, when enabled, runs every VMM of the slot under Firecracker's jailer.
	Jail         SlotJail
	Runner       HostCommandRunner
	Prober       HealthProber
	ReadyTimeout time.Duration
	PollInterval time.Duration
	OnSlotExited func(plan CISlotPlan)

	mu         sync.Mutex
	activeVMs  map[int64][]runningSlotVM
	lastProofs map[int64]GuestJITExecutionProof
}

// NewKVMFirecrackerSlotBackend constructs a Linux /dev/kvm multi-microVM slot backend.
func NewKVMFirecrackerSlotBackend(fcBin, kernelPath string, vcpu, memMiB int64) (*KVMFirecrackerSlotBackend, error) {
	if strings.TrimSpace(fcBin) == "" {
		fcBin = "firecracker"
	}
	if strings.TrimSpace(kernelPath) == "" {
		return nil, errors.New("fccompose: kernelPath is required for KVMFirecrackerSlotBackend")
	}
	if !VmConfigValid(vcpu, memMiB, 3) {
		return nil, fmt.Errorf("fccompose: invalid KVM slot VM config (vcpu=%d mem_mib=%d)", vcpu, memMiB)
	}
	return &KVMFirecrackerSlotBackend{
		FirecrackerBin: fcBin,
		KernelPath:     kernelPath,
		VCPU:           vcpu,
		MemMiB:         memMiB,
		HaltPollPath:   KVMHaltPollParamPath,
		ProcMounts:     ReadHostProcMounts,
		Runner:         ExecHostCommandRunner{},
		Prober:         NetHealthProber{},
		ReadyTimeout:   15 * time.Second,
		PollInterval:   75 * time.Millisecond,
		activeVMs:      make(map[int64][]runningSlotVM),
		lastProofs:     make(map[int64]GuestJITExecutionProof),
	}, nil
}

// LastProof returns the most recent verified GuestJITExecutionProof for a slot.
func (b *KVMFirecrackerSlotBackend) LastProof(slot int64) (GuestJITExecutionProof, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.lastProofs[slot]
	return p, ok
}

// InjectAndVerifyJIT streams JITRunnerPayload over Firecracker virtio-vsock and reads GuestJITExecutionProof (#2).
func InjectAndVerifyJIT(ctx context.Context, vsockUDSPath string, guestPort uint32, payload JITRunnerPayload) (GuestJITExecutionProof, error) {
	if !JitDeliverySafe(true, payload.Ephemeral, true, false) {
		return GuestJITExecutionProof{}, errors.New("fccompose: JitDeliverySafe refused JIT token delivery")
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", vsockUDSPath)
	if err != nil {
		return GuestJITExecutionProof{}, fmt.Errorf("fccompose: dial vsock %s: %w", vsockUDSPath, err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", guestPort); err != nil {
		return GuestJITExecutionProof{}, fmt.Errorf("fccompose: vsock CONNECT %d: %w", guestPort, err)
	}
	rd := bufio.NewReader(conn)
	okLine, err := rd.ReadString('\n')
	if err != nil || !strings.HasPrefix(okLine, "OK ") {
		return GuestJITExecutionProof{}, fmt.Errorf("fccompose: vsock handshake rejected (%q, err=%v)", strings.TrimSpace(okLine), err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return GuestJITExecutionProof{}, err
	}
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		return GuestJITExecutionProof{}, err
	}
	proofLine, err := rd.ReadBytes('\n')
	if err != nil && len(proofLine) == 0 {
		return GuestJITExecutionProof{}, fmt.Errorf("fccompose: read guest JIT proof: %w", err)
	}
	var proof GuestJITExecutionProof
	if err := json.Unmarshal(bytes.TrimSpace(proofLine), &proof); err != nil {
		return GuestJITExecutionProof{}, fmt.Errorf("fccompose: decode guest JIT proof: %w", err)
	}
	if proof.TokenOnDisk {
		return GuestJITExecutionProof{}, errors.New("fccompose: guest reported JIT token written to disk (violates JitDeliverySafe)")
	}
	if !proof.AllSiblingsHealthy {
		return GuestJITExecutionProof{}, fmt.Errorf("fccompose: guest runner sibling DAG check failed (verified=%v)", proof.SiblingsVerified)
	}
	return proof, nil
}

// BootSlot sets up fcbr<slot>, boots all microVMs layer-by-layer, and injects --jitconfig over
// virtio-vsock. A slot running a real Actions job is torn down in the background when it ends.
func (b *KVMFirecrackerSlotBackend) BootSlot(ctx context.Context, plan CISlotPlan, payload JITRunnerPayload) error {
	if err := b.bootSlot(ctx, plan, payload); err != nil {
		return err
	}
	if payload.EncodedJITConfig != "" && payload.EncodedJITConfig != "EPHEMERAL_VSOCK_RAM_ONLY_SMOKE_JIT_TOKEN" {
		for _, n := range plan.Nodes {
			if n.IsRunner {
				go b.watchEphemeralRunnerExit(plan, nodeLogPath(n))
				break
			}
		}
	}
	return nil
}

func (b *KVMFirecrackerSlotBackend) stagePlanReadOnlyDrives(plan CISlotPlan) (CISlotPlan, error) {
	mounts := ""
	if b.ProcMounts != nil {
		mounts = b.ProcMounts()
	}
	stageDir := strings.TrimSpace(b.LocalDriveStageDir)
	if stageDir == "" && len(plan.Nodes) > 0 {
		slotWorkRoot := filepath.Dir(filepath.Dir(plan.Nodes[0].VMConfigPath))
		candidate := filepath.Join(slotWorkRoot, "local-golden")
		if IsSharedOrNetworkFSType(MountFSTypeForPath(candidate, mounts)) {
			candidate = filepath.Join(os.TempDir(), "fc-compose-local-golden")
		}
		stageDir = candidate
	}
	plan.Nodes = append([]CISlotNode(nil), plan.Nodes...)
	for i, n := range plan.Nodes {
		if _, err := os.Stat(n.GoldenRootfsPath); err != nil {
			return plan, fmt.Errorf("fccompose: missing golden rootfs %s: %w", n.GoldenRootfsPath, err)
		}
		localGolden, _, err := StageReadOnlyExt4Local(n.GoldenRootfsPath, stageDir, mounts)
		if err != nil {
			return plan, err
		}
		plan.Nodes[i].GoldenRootfsPath = localGolden
		if n.RunnerDrivePath != "" {
			if _, statErr := os.Stat(n.RunnerDrivePath); statErr == nil {
				localRunner, _, rerr := StageReadOnlyExt4Local(n.RunnerDrivePath, stageDir, mounts)
				if rerr != nil {
					return plan, rerr
				}
				plan.Nodes[i].RunnerDrivePath = localRunner
			}
		}
	}
	return plan, nil
}

func (b *KVMFirecrackerSlotBackend) bootSlot(ctx context.Context, plan CISlotPlan, payload JITRunnerPayload) error {
	if !SlotValid(plan.Slot) {
		return fmt.Errorf("fccompose: invalid slot %d", plan.Slot)
	}
	plan, err := b.useJailSockets(plan)
	if err != nil {
		return err
	}
	// Clamp host KVM halt_poll_ns=0 best-effort before booting slot microVMs (#19).
	_, _ = ClampKVMHaltPoll(b.HaltPollPath)

	plan, err = b.stagePlanReadOnlyDrives(plan)
	if err != nil {
		return err
	}
	if err := WriteSlotVMConfigs(plan, b.KernelPath, b.VCPU, b.MemMiB); err != nil {
		return err
	}
	// Create sparse ephemeral scratch block files + ensure golden rootfs exists
	for _, n := range plan.Nodes {
		if _, err := os.Stat(n.GoldenRootfsPath); err != nil {
			return fmt.Errorf("fccompose: missing golden rootfs %s: %w", n.GoldenRootfsPath, err)
		}
		_ = os.Remove(n.VsockPath)
		if info, statErr := os.Stat(n.ScratchDrivePath); statErr == nil && info.Size() > 0 {
			continue
		}
		f, err := os.OpenFile(n.ScratchDrivePath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		scratchMiB := b.ScratchSizeMiB
		if scratchMiB <= 0 {
			scratchMiB = 16
			if n.IsRunner || n.Name == "postgres" {
				scratchMiB = 4096
			}
		}
		_ = f.Truncate(scratchMiB << 20)
		_ = f.Close()
		if scratchMiB >= 256 {
			_ = b.Runner.Run(ctx, "mkfs.ext4", "-F", "-q", n.ScratchDrivePath)
		}
	}

	// 1. Setup isolated bridge fcbr<slot> + iptables cross-slot & IMDS block (#1)
	_ = b.Runner.Run(ctx, "ip", "link", "del", plan.BridgeName)
	if err := b.Runner.Run(ctx, "ip", "link", "add", "name", plan.BridgeName, "type", "bridge"); err != nil {
		return err
	}
	if err := b.Runner.Run(ctx, "ip", "addr", "add", plan.BridgeGatewayCIDR, "dev", plan.BridgeName); err != nil {
		return err
	}
	if err := b.Runner.Run(ctx, "ip", "link", "set", plan.BridgeName, "up"); err != nil {
		return err
	}
	for _, r := range slotFirewall(plan, b.Jail, b.DenyTCPPorts...) {
		if err := b.Runner.Run(ctx, r.bin, r.args(r.op)...); err != nil && r.blocks() {
			_ = b.TeardownSlot(context.Background(), plan)
			return fmt.Errorf("fccompose: slot %d isolation rule not installed: %w", plan.Slot, err)
		}
	}

	for _, n := range plan.Nodes {
		_ = b.Runner.Run(ctx, "ip", "link", "del", n.TAPDevice)
		tapArgs := []string{"tuntap", "add", "dev", n.TAPDevice, "mode", "tap"}
		if b.Jail.Enabled() {
			// The unprivileged VMM may attach to this TAP device and to no other.
			tapArgs = append(tapArgs, "user", fmt.Sprintf("%d", b.Jail.UID))
		}
		if err := b.Runner.Run(ctx, "ip", tapArgs...); err != nil {
			_ = b.TeardownSlot(context.Background(), plan)
			return err
		}
		if err := b.Runner.Run(ctx, "ip", "link", "set", n.TAPDevice, "master", plan.BridgeName); err != nil {
			_ = b.TeardownSlot(context.Background(), plan)
			return err
		}
		if err := b.Runner.Run(ctx, "ip", "link", "set", n.TAPDevice, "up"); err != nil {
			_ = b.TeardownSlot(context.Background(), plan)
			return err
		}
	}

	// 2. Boot microVMs strictly layer-by-layer (L0 -> L1 -> L2 -> L3 -> L4) (#3)
	healthyLayer := int64(-1)
	for layer := int64(0); layer <= 4; layer++ {
		var layerNodes []CISlotNode
		for _, n := range plan.Nodes {
			if n.Layer == layer {
				layerNodes = append(layerNodes, n)
			}
		}
		for _, n := range layerNodes {
			if len(plan.Nodes) > 1 && !CanBootInLayer(n.ServiceID, healthyLayer) {
				_ = b.TeardownSlot(context.Background(), plan)
				return fmt.Errorf("fccompose: CanBootInLayer refused %s (layer=%d healthy=%d)", n.Name, n.Layer, healthyLayer)
			}
			logPath := filepath.Join(filepath.Dir(n.VMConfigPath), fmt.Sprintf("%s.log", n.Name))
			pid, stopFn, err := b.startNode(ctx, plan.Slot, n, logPath)
			if err != nil {
				_ = b.TeardownSlot(context.Background(), plan)
				return fmt.Errorf("fccompose: boot microVM %s: %w", n.Name, err)
			}
			b.mu.Lock()
			b.activeVMs[plan.Slot] = append(b.activeVMs[plan.Slot], runningSlotVM{
				node:   n,
				pid:    pid,
				log:    logPath,
				stopFn: stopFn,
				// Only a process the kernel has shown us can later be said to be gone.
				seen: pid > 1 && !processGone(b.Jail.proc(), pid),
			})
			b.mu.Unlock()
		}
		for _, n := range layerNodes {
			logPath := filepath.Join(filepath.Dir(n.VMConfigPath), fmt.Sprintf("%s.log", n.Name))
			if err := b.waitSlotNodeReady(ctx, n, logPath); err != nil {
				_ = b.TeardownSlot(context.Background(), plan)
				return err
			}
		}
		healthyLayer = layer
	}
	// The job's token is delivered only to a slot whose every VMM is provably jailed.
	if err := b.verifyJails(plan); err != nil {
		_ = b.TeardownSlot(context.Background(), plan)
		return err
	}

	// 3. Stream ephemeral --jitconfig over virtio-vsock port 10443 & verify cross-VM sibling mesh (#2)
	var runnerNode CISlotNode
	for _, n := range plan.Nodes {
		if n.IsRunner {
			runnerNode = n
			break
		}
	}
	proof, err := InjectAndVerifyJIT(ctx, runnerNode.VsockPath, 10443, payload)
	if err != nil {
		_ = b.TeardownSlot(context.Background(), plan)
		return err
	}
	b.mu.Lock()
	b.lastProofs[plan.Slot] = proof
	b.mu.Unlock()
	return nil
}

// resolvedPath follows symlinks, as the jailer does before it names the jail directory.
func resolvedPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// useJailSockets points each node's vsock path at the socket its jailed VMM will create.
func (b *KVMFirecrackerSlotBackend) useJailSockets(plan CISlotPlan) (CISlotPlan, error) {
	if err := b.Jail.Validate(); err != nil || !b.Jail.Enabled() {
		return plan, err
	}
	plan.Nodes = append([]CISlotNode(nil), plan.Nodes...)
	for i, n := range plan.Nodes {
		_, _, root := jailDirs(plan.Slot, n, resolvedPath(b.FirecrackerBin))
		sock := filepath.Join(root, "v.sock")
		if len(sock) > maxUnixSocketPath {
			return plan, fmt.Errorf("fccompose: jail socket path is %d bytes, longer than %d; use a shorter build directory: %s", len(sock), maxUnixSocketPath, sock)
		}
		plan.Nodes[i].VsockPath = sock
	}
	return plan, nil
}

// startNode launches one VMM, under the jailer when the backend has a jail.
func (b *KVMFirecrackerSlotBackend) startNode(ctx context.Context, slot int64, n CISlotNode, logPath string) (int, func() error, error) {
	if !b.Jail.Enabled() {
		return b.Runner.StartDaemon(ctx, logPath, b.FirecrackerBin, "--no-api", "--config-file", n.VMConfigPath)
	}
	jn, err := b.Jail.prepare(slot, n, b.FirecrackerBin)
	if err != nil {
		return 0, nil, err
	}
	_, stopJailer, err := b.Runner.StartDaemon(ctx, logPath, b.Jail.JailerBin, jn.args...)
	if err != nil {
		return 0, nil, err
	}
	// The jailer exits once the VMM runs in its own PID namespace, so the VMM is stopped
	// through its cgroup and not through the process started here.
	stop := func() error { return errors.Join(b.Jail.kill(jn.id), stopJailer()) }
	pid, err := b.Jail.pid(ctx, jn)
	if err != nil {
		_ = stop()
		raw, _ := os.ReadFile(logPath)
		return 0, nil, fmt.Errorf("%w; output:\n%s", err, raw)
	}
	return pid, stop, nil
}

// verifyJails checks every running VMM of the slot against the kernel's record of it.
func (b *KVMFirecrackerSlotBackend) verifyJails(plan CISlotPlan) error {
	if !b.Jail.Enabled() {
		return nil
	}
	b.mu.Lock()
	vms := append([]runningSlotVM(nil), b.activeVMs[plan.Slot]...)
	b.mu.Unlock()
	if len(vms) != len(plan.Nodes) {
		return fmt.Errorf("fccompose: slot %d has %d running microVMs, planned %d", plan.Slot, len(vms), len(plan.Nodes))
	}
	for _, vm := range vms {
		_, dir, root := jailDirs(plan.Slot, vm.node, resolvedPath(b.FirecrackerBin))
		if err := b.Jail.Verify(jailedNode{id: jailID(plan.Slot, vm.node), dir: dir, root: root}, vm.pid); err != nil {
			return err
		}
	}
	return nil
}

func (b *KVMFirecrackerSlotBackend) watchEphemeralRunnerExit(plan CISlotPlan, runnerLog string) {
	for {
		time.Sleep(500 * time.Millisecond)
		b.mu.Lock()
		_, active := b.activeVMs[plan.Slot]
		b.mu.Unlock()
		if !active {
			return
		}
		raw, err := os.ReadFile(runnerLog)
		if err == nil && strings.Contains(string(raw), "FC_RUNNER_EXEC_DONE") {
			_ = os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(runnerLog)), fmt.Sprintf("last-slot-%02d-runner.log", plan.Slot)), raw, 0o644)
			time.Sleep(300 * time.Millisecond)
			_ = b.TeardownSlot(context.Background(), plan)
			if b.OnSlotExited != nil {
				b.OnSlotExited(plan)
			}
			return
		}
	}
}

func (b *KVMFirecrackerSlotBackend) waitSlotNodeReady(ctx context.Context, n CISlotNode, logPath string) error {
	deadline := time.Now().Add(b.ReadyTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if n.IsRunner {
			raw, _ := os.ReadFile(logPath)
			if _, statErr := os.Stat(n.VsockPath); statErr == nil && strings.Contains(string(raw), "FC_RUNNER_VSOCK_LISTENING") {
				return nil
			}
		} else if n.Port == 0 {
			raw, _ := os.ReadFile(logPath)
			if strings.Contains(string(raw), "FC_MIGRATE_DONE") {
				return nil
			}
		} else {
			spec := ServiceSpec{
				ID:   n.ServiceID,
				Name: n.Name,
				Port: n.Port,
			}
			if n.Name == "postgres" || n.HealthScheme == "tcp" {
				spec.HealthURL = fmt.Sprintf("tcp://%s:%d", n.GuestIP, n.Port)
			} else {
				spec.HealthURL = fmt.Sprintf("http://%s:%d/health", n.GuestIP, n.Port)
			}
			if b.Prober.Probe(ctx, spec) == nil {
				return nil
			}
		}
		time.Sleep(b.PollInterval)
	}
	raw, _ := os.ReadFile(logPath)
	return fmt.Errorf("fccompose: microVM %s (%s) timed out waiting for readiness; console:\n%s", n.Name, n.GuestIP, string(raw))
}

// TeardownSlot stops every microVM in exact reverse-DAG order (L4 -> L0) and wipes bridge, TAPs, and scratch files.
func (b *KVMFirecrackerSlotBackend) TeardownSlot(ctx context.Context, plan CISlotPlan) error {
	b.mu.Lock()
	vms := append([]runningSlotVM(nil), b.activeVMs[plan.Slot]...)
	delete(b.activeVMs, plan.Slot)
	b.mu.Unlock()

	sort.SliceStable(vms, func(i, j int) bool {
		if vms[i].node.Layer != vms[j].node.Layer {
			return TeardownPrecedes(vms[i].node.ServiceID, vms[j].node.ServiceID)
		}
		return vms[i].node.ServiceID > vms[j].node.ServiceID
	})
	for _, vm := range vms {
		if vm.stopFn != nil {
			_ = vm.stopFn()
		}
	}
	exportErr := b.harvestExport(ctx, plan)
	for _, n := range plan.Nodes {
		_ = b.Runner.Run(ctx, "ip", "link", "del", n.TAPDevice)
	}
	_ = b.Runner.Run(ctx, "ip", "link", "del", plan.BridgeName)
	// Blocking rules go last, after the bridge they guard is gone.
	rules := slotFirewall(plan, b.Jail, b.DenyTCPPorts...)
	for i := len(rules) - 1; i >= 0; i-- {
		_ = b.Runner.Run(ctx, rules[i].bin, rules[i].args("-D")...)
	}
	var jailErr error
	if b.Jail.Enabled() {
		for _, n := range plan.Nodes {
			_, dir, root := jailDirs(plan.Slot, n, resolvedPath(b.FirecrackerBin))
			jailErr = errors.Join(jailErr, b.Jail.remove(jailedNode{id: jailID(plan.Slot, n), dir: dir, root: root}))
		}
	}
	return errors.Join(exportErr, jailErr, WipeSlotEphemeralArtifacts(plan))
}

// harvestExport copies /scratch/export out of the runner's drive into ExportDir. The guest had
// full control of that filesystem, so the host kernel never mounts it: debugfs reads it in user
// space, and in a jailed slot it runs as the slot's unprivileged user, which also means no file
// it writes can be owned by root.
func (b *KVMFirecrackerSlotBackend) harvestExport(ctx context.Context, plan CISlotPlan) error {
	if strings.TrimSpace(b.ExportDir) == "" {
		return nil
	}
	for _, n := range plan.Nodes {
		if !n.IsRunner || n.ScratchDrivePath == "" {
			continue
		}
		if _, err := os.Stat(n.ScratchDrivePath); err != nil {
			continue
		}
		staging := filepath.Join(filepath.Dir(n.ScratchDrivePath), "export-staging")
		if err := os.MkdirAll(staging, 0o700); err != nil {
			return err
		}
		cmd := []string{"debugfs", "-R", fmt.Sprintf("rdump /export %q", staging), n.ScratchDrivePath}
		if b.Jail.Enabled() {
			if err := b.Jail.own(staging); err != nil {
				return err
			}
			uid := fmt.Sprintf("%d", b.Jail.UID)
			cmd = append([]string{"setpriv", "--reuid", uid, "--regid", uid, "--clear-groups", "--no-new-privs"}, cmd...)
		}
		if err := b.Runner.Run(ctx, cmd[0], cmd[1:]...); err != nil {
			return fmt.Errorf("fccompose: read the job's exported files: %w", err)
		}
		// A job that exported nothing has no such directory.
		src := filepath.Join(staging, "export")
		if st, err := os.Lstat(src); err != nil || !st.IsDir() {
			continue
		}
		if err := os.MkdirAll(b.ExportDir, 0o755); err != nil {
			return err
		}
		if err := b.Runner.Run(ctx, "cp", "-a", src+"/.", b.ExportDir+"/"); err != nil {
			return fmt.Errorf("fccompose: copy the job's exported files: %w", err)
		}
	}
	return nil
}

// CISmokeReport summarizes a full live multi-microVM Firecracker /dev/kvm CI slot boot + vsock JIT verification.
type CISmokeReport struct {
	Slot         int64                  `json:"slot"`
	Bridge       string                 `json:"bridge"`
	Subnet       string                 `json:"subnet"`
	MicroVMCount int                    `json:"microvm_count"`
	BootDuration string                 `json:"boot_duration"`
	Proof        GuestJITExecutionProof `json:"guest_jit_proof"`
	FleetRepos   int                    `json:"fleet_repos_configured"`
	TornDown     bool                   `json:"torn_down_cleanly"`
	// SiblingReady is each named sibling's guest uptime, in ms, when its port first accepted.
	SiblingReady map[string]SiblingTiming `json:"sibling_ready,omitempty"`
}

// RunCISmokeE2E boots a full 6-microVM CI job slot, proves virtio-vsock JIT delivery + sibling mesh, and tears down.
func RunCISmokeE2E(ctx context.Context, backend *KVMFirecrackerSlotBackend, slot, jobID int64, repo string, goldenDir, workDir string) (CISmokeReport, error) {
	if backend.ScratchSizeMiB <= 0 {
		backend.ScratchSizeMiB = 16
	}
	labels := LabelsForRepo(repo)
	plan, err := BuildCISlotPlan(slot, jobID, 1, repo, labels, goldenDir, workDir, CITopology())
	if err != nil {
		return CISmokeReport{}, err
	}
	t0 := time.Now()
	payload := JITRunnerPayload{
		Slot:             slot,
		JobID:            jobID,
		Repo:             repo,
		RunnerName:       fmt.Sprintf("fc-graviton-s%02d-job-%d", slot, jobID),
		Labels:           labels,
		EncodedJITConfig: "EPHEMERAL_VSOCK_RAM_ONLY_SMOKE_JIT_TOKEN",
		Ephemeral:        true,
	}
	if err := backend.BootSlot(ctx, plan, payload); err != nil {
		return CISmokeReport{}, err
	}
	bootDur := time.Since(t0).Round(time.Millisecond)
	proof, _ := backend.LastProof(slot)
	if err := backend.TeardownSlot(ctx, plan); err != nil {
		return CISmokeReport{}, err
	}
	return CISmokeReport{
		Slot:         slot,
		Bridge:       plan.BridgeName,
		Subnet:       plan.SubnetCIDR,
		MicroVMCount: len(plan.Nodes),
		BootDuration: bootDur.String(),
		Proof:        proof,
		FleetRepos:   len(DefaultCodeRepoFleet()),
		TornDown:     true,
	}, nil
}

// RunCIExec boots a repo's Alpine 3.21 Firecracker microVM topology on /dev/kvm (e.g. inside GitHub's ubuntu-24.04 cloud runner),
// streams execCmd over virtio-vsock port 10443, tails live guest console output, tears down in reverse-DAG order, and returns the guest exit code.
func RunCIExec(ctx context.Context, backend *KVMFirecrackerSlotBackend, slot, jobID int64, repo, goldenDir, workDir, workspaceDir, execCmd string, out io.Writer) (CISmokeReport, int, error) {
	return RunCIExecTopology(ctx, backend, slot, jobID, repo, goldenDir, workDir, workspaceDir, execCmd, resolveExecTopology(repo, goldenDir), out)
}

// RunCIExecTopology is RunCIExec with the microVM topology chosen by the caller (see
// NamedSiblingTopology). backend.CacheDrivePath, when set, is attached to the runner.
func RunCIExecTopology(ctx context.Context, backend *KVMFirecrackerSlotBackend, slot, jobID int64, repo, goldenDir, workDir, workspaceDir, execCmd string, specs []ServiceSpec, out io.Writer) (CISmokeReport, int, error) {
	if strings.TrimSpace(execCmd) == "" {
		return CISmokeReport{}, 2, errors.New("fccompose: execCmd is required for RunCIExec")
	}
	return runSlotJob(ctx, backend, slot, jobID, repo, goldenDir, workDir, workspaceDir, execCmd, "", specs, out)
}

// RunCIActionsJob boots the slot and runs one GitHub Actions job in it: GitHub's own runner,
// from the read-only drive backend.RunnerDrivePath, registered with the single-use jitConfig.
// The config travels over vsock after the jail check and is never written to the host's disk.
// The returned code is the job's: 0 passed, 130 canceled, anything else failed.
func RunCIActionsJob(ctx context.Context, backend *KVMFirecrackerSlotBackend, slot, jobID int64, repo, goldenDir, workDir, jitConfig string, specs []ServiceSpec, out io.Writer) (CISmokeReport, int, error) {
	if strings.TrimSpace(jitConfig) == "" || strings.TrimSpace(backend.RunnerDrivePath) == "" {
		return CISmokeReport{}, 2, errors.New("fccompose: an Actions job needs a JIT config and a runner drive")
	}
	return runSlotJob(ctx, backend, slot, jobID, repo, goldenDir, workDir, "", "", strings.TrimSpace(jitConfig), specs, out)
}

// stopGrace is how long before the host's own limit the guest interrupts the runner, so that
// the runner has time to end the job at GitHub.
const stopGrace = time.Minute

// stopAfterSec is the guest's limit for a job whose host stops at ctx's deadline: 0 without a
// deadline, or with one too near for the runner to be interrupted in time.
func stopAfterSec(ctx context.Context, now time.Time) int64 {
	deadline, ok := ctx.Deadline()
	if left := deadline.Sub(now) - stopGrace; ok && left >= time.Second {
		return int64(left / time.Second)
	}
	return 0
}

func runSlotJob(ctx context.Context, backend *KVMFirecrackerSlotBackend, slot, jobID int64, repo, goldenDir, workDir, workspaceDir, execCmd, jitConfig string, specs []ServiceSpec, out io.Writer) (CISmokeReport, int, error) {
	labels := LabelsForRepo(repo)
	plan, err := BuildCISlotPlan(slot, jobID, 1, repo, labels, goldenDir, workDir, specs)
	if err != nil {
		return CISmokeReport{}, 1, err
	}
	var runnerNode CISlotNode
	for i, n := range plan.Nodes {
		if n.IsRunner {
			plan.Nodes[i].CacheDrivePath = strings.TrimSpace(backend.CacheDrivePath)
			plan.Nodes[i].LangDrivePath = strings.TrimSpace(backend.LangDrivePath)
			plan.Nodes[i].RunnerDrivePath = strings.TrimSpace(backend.RunnerDrivePath)
			runnerNode = plan.Nodes[i]
			break
		}
	}
	if strings.TrimSpace(workspaceDir) != "" {
		scratchRoot := filepath.Join(filepath.Dir(runnerNode.ScratchDrivePath), "stage-scratch")
		stageWS := filepath.Join(scratchRoot, "workspace")
		if err := os.MkdirAll(stageWS, 0o755); err != nil {
			return CISmokeReport{}, 1, err
		}
		if err := backend.Runner.Run(ctx, "cp", "-a", filepath.Clean(workspaceDir)+"/.", stageWS+"/"); err != nil {
			_ = os.RemoveAll(scratchRoot)
			return CISmokeReport{}, 1, err
		}
		scratchMiB := backend.ScratchSizeMiB
		if scratchMiB <= 0 {
			scratchMiB = 4096
		}
		f, err := os.OpenFile(runnerNode.ScratchDrivePath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			_ = os.RemoveAll(scratchRoot)
			return CISmokeReport{}, 1, err
		}
		_ = f.Truncate(scratchMiB << 20)
		_ = f.Close()
		mkErr := backend.Runner.Run(ctx, "mkfs.ext4", "-F", "-q", "-d", scratchRoot, runnerNode.ScratchDrivePath)
		_ = os.RemoveAll(scratchRoot)
		if mkErr != nil {
			return CISmokeReport{}, 1, mkErr
		}
	}

	t0 := time.Now()
	payload := JITRunnerPayload{
		Slot:             slot,
		JobID:            jobID,
		Repo:             repo,
		RunnerName:       fmt.Sprintf("fc-cloud-s%02d-job-%d", slot, jobID),
		Labels:           labels,
		EncodedJITConfig: "EPHEMERAL_VSOCK_RAM_ONLY_SMOKE_JIT_TOKEN",
		ExecCommand:      execCmd,
		Ephemeral:        true,
	}
	if jitConfig != "" {
		payload.EncodedJITConfig = jitConfig
		payload.StopAfterSec = stopAfterSec(ctx, time.Now())
	}
	// This function waits for the job and tears the slot down itself.
	if err := backend.bootSlot(ctx, plan, payload); err != nil {
		return CISmokeReport{}, 1, err
	}
	bootDur := time.Since(t0).Round(time.Millisecond)
	proof, _ := backend.LastProof(slot)
	readyMS := SiblingReadyMillis(plan)
	if out != nil && backend.Jail.Enabled() {
		for _, n := range plan.Nodes {
			_, _ = fmt.Fprintf(out, "FC_JAIL_VERIFIED name=%s uid=%d chroot=yes caps=0 seccomp=filter pid_ns=own mnt_ns=own cgroup=%s/%s\n", n.Name, backend.Jail.UID, jailParentCgroup, jailID(plan.Slot, n))
		}
	}
	if out != nil {
		for _, n := range plan.Nodes {
			if tm, ok := readyMS[n.Name]; ok {
				_, _ = fmt.Fprintf(out, "FC_SIBLING_READY name=%s addr=%s:%d guest_uptime_ms=%d service_start_ms=%d\n", n.Name, n.GuestIP, n.Port, tm.UptimeMS, tm.ServiceStartMS())
			}
		}
	}

	stop := func(code int, err error) (CISmokeReport, int, error) {
		_ = backend.TeardownSlot(context.Background(), plan)
		return CISmokeReport{}, code, err
	}
	poll := backend.PollInterval
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	maxConsole := backend.MaxConsoleBytes
	if maxConsole <= 0 {
		maxConsole = 256 << 20
	}
	con := consoleReader{path: nodeLogPath(runnerNode), out: out}
	defer con.close()
	exitCode := -1
	for exitCode < 0 {
		// The state is read before the console, so nothing written before the end is missed.
		ctxErr := ctx.Err()
		exitCode = con.read()
		switch {
		case exitCode >= 0:
		case ctxErr != nil:
			return stop(124, ctxErr)
		case backend.vmmGone(slot, runnerNode.Name):
			// What it wrote last may have arrived after the read above.
			if exitCode = con.read(); exitCode < 0 {
				return stop(125, errors.New("fccompose: the job's microVM is gone without a result; the host ends one that takes more memory than its limit"))
			}
		case con.size > maxConsole:
			return stop(124, fmt.Errorf("fccompose: the job wrote more than %d bytes to its console", maxConsole))
		case jitConfig != "" && backend.JobWait > 0 && !con.jobStarted && time.Since(t0) > backend.JobWait:
			return stop(124, fmt.Errorf("fccompose: GitHub gave the runner no job within %s", backend.JobWait))
		default:
			time.Sleep(poll)
		}
	}
	// The guest's exit code stands either way; what teardown left behind is reported, not hidden.
	downErr := backend.TeardownSlot(context.Background(), plan)
	if downErr != nil && out != nil {
		_, _ = fmt.Fprintf(out, "FC_TEARDOWN_INCOMPLETE slot=%d: %v\n", slot, downErr)
	}
	return CISmokeReport{
		Slot:         slot,
		Bridge:       plan.BridgeName,
		Subnet:       plan.SubnetCIDR,
		MicroVMCount: len(plan.Nodes),
		BootDuration: bootDur.String(),
		Proof:        proof,
		FleetRepos:   len(DefaultCodeRepoFleet()),
		TornDown:     downErr == nil,
		SiblingReady: readyMS,
	}, exitCode, nil
}

// vmmGone reports that the VMM of a node of the slot no longer runs. Without this a job whose
// microVM the host killed, for memory or anything else, was waited for without end (#22).
func (b *KVMFirecrackerSlotBackend) vmmGone(slot int64, name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, vm := range b.activeVMs[slot] {
		if vm.node.Name == name && vm.seen {
			return processGone(b.Jail.proc(), vm.pid)
		}
	}
	return false
}

// processGone reads the kernel's record of a process: true if there is none, or if the process
// is dead and only waits to be collected. A host without that record says nothing.
func processGone(proc string, pid int) bool {
	if _, err := os.Stat(filepath.Join(proc, "self")); err != nil {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "stat"))
	if err != nil {
		return os.IsNotExist(err)
	}
	at := bytes.LastIndexByte(raw, ')')
	return at >= 0 && at+2 < len(raw) && raw[at+2] == 'Z'
}

// kernelStamp is how a kernel message on the console starts.
var kernelStamp = regexp.MustCompile(`\[ *\d+\.\d{6}\] `)

// consoleReader follows the runner microVM's console log and picks out how the job ended.
type consoleReader struct {
	path       string
	out        io.Writer
	f          *os.File
	size       int64
	line       []byte // the unfinished last line
	head       string // the start of a line that a kernel message cut in two
	jobStarted bool   // GitHub's runner said it was given a job
}

func (c *consoleReader) close() {
	if c.f != nil {
		_ = c.f.Close()
	}
}

// read copies what is new to out and returns the job's exit code, or -1 while there is none.
func (c *consoleReader) read() int {
	if c.f == nil {
		f, err := os.Open(c.path)
		if err != nil {
			return -1
		}
		c.f = f
	}
	// One bounded chunk per call: the caller checks its limits between chunks.
	chunk, _ := io.ReadAll(io.LimitReader(c.f, 4<<20))
	c.size += int64(len(chunk))
	if c.out != nil {
		_, _ = c.out.Write(chunk)
	}
	code := -1
	c.line = append(c.line, chunk...)
	for code < 0 {
		nl := bytes.IndexByte(c.line, '\n')
		if nl < 0 {
			break
		}
		line := string(c.line[:nl])
		c.line = c.line[nl+1:]
		// The kernel shares the console with the guest and can write into the middle of a line. Its
		// message ends at the line break; the rest of the guest's line follows.
		if at := kernelStamp.FindStringIndex(line); at != nil {
			c.head += line[:at[0]]
			c.head = c.head[max(0, len(c.head)-1024):]
			continue
		}
		line, c.head = c.head+line, ""
		if _, tail, ok := strings.Cut(line, "FC_EXEC_EXIT code="); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(tail)); err == nil && n >= 0 {
				code = n
			}
		} else if strings.Contains(line, "Firecracker exiting") {
			code = 125 // gone without a result: a guest crash or a power-off by the job
		} else if strings.Contains(line, "Running job: ") {
			c.jobStarted = true
		}
	}
	if len(c.line) > 1<<16 {
		c.line = append([]byte(nil), c.line[len(c.line)-1024:]...) // nothing looked for is this long
	}
	return code
}

// DefaultCodeRepoFleet returns all Linux/Firecracker-compatible code repositories from DefaultRepoLabelCutover (#6).
func DefaultCodeRepoFleet() []RepoLabelMapping {
	var out []RepoLabelMapping
	for _, m := range DefaultRepoLabelCutover() {
		if !m.RequiresMacOSHost {
			out = append(out, m)
		}
	}
	return out
}

// TopologyForRepo selects SingleVMRunnerTopology for pure unit/compiler repos and full CITopology for multi-service DB/chain repos.
func TopologyForRepo(repo string) []ServiceSpec {
	switch strings.ToLower(strings.TrimSpace(repo)) {
	case "imagine-27/ledger":
		return CITopology()
	default:
		return SingleVMRunnerTopology()
	}
}

// resolveExecTopology degrades gracefully to SingleVMRunnerTopology when goldenDir only staged gh-runner.ext4.
func resolveExecTopology(repo, goldenDir string) []ServiceSpec {
	topo := TopologyForRepo(repo)
	if len(topo) <= 1 {
		return topo
	}
	if _, err := os.Stat(filepath.Join(goldenDir, "gh-runner.ext4")); err != nil {
		return topo
	}
	for _, s := range topo {
		if s.ID == ServiceIDGHRunner {
			continue
		}
		if _, err := os.Stat(filepath.Join(goldenDir, s.Name+".ext4")); err != nil {
			return SingleVMRunnerTopology()
		}
	}
	return topo
}

// LabelsForRepo returns the exact JIT runner label set for any configured code repo (or defaults if unlisted).
func LabelsForRepo(repo string) []string {
	for _, m := range DefaultRepoLabelCutover() {
		if strings.EqualFold(m.Repo, strings.TrimSpace(repo)) {
			if len(m.JITRunnerLabels) > 0 {
				return append([]string(nil), m.JITRunnerLabels...)
			}
			return append([]string(nil), m.RunsOnLabels...)
		}
	}
	return []string{"self-hosted", "linux", "arm64", "fc-graviton"}
}

// QueuedWorkflowJob represents a queued GitHub Actions workflow job discovered via zero-inbound outbound polling.
type QueuedWorkflowJob struct {
	Repo   string   `json:"repo"`
	RunID  int64    `json:"run_id"`
	JobID  int64    `json:"job_id"`
	Name   string   `json:"name"`
	Labels []string `json:"labels"`
}

// MultiRepoFleetPoller polls all configured code repositories over outbound HTTPS (0 inbound ports — GravitonMetalValid).
type MultiRepoFleetPoller struct {
	BaseURL   string
	Token     string
	Repos     []RepoLabelMapping
	Allocator *SlotAllocator
	Minter    JITConfigMinter
	Backend   SlotLifecycleBackend
	GoldenDir string
	WorkDir   string
	Client    *http.Client
	Now       func() time.Time

	mu         sync.Mutex
	dispatched map[int64]CISlotPlan
}

// NewMultiRepoFleetPoller constructs a zero-inbound multi-repo GitHub Actions queue poller across all code repos.
func NewMultiRepoFleetPoller(token string, maxSlots int64, goldenDir, workDir string, minter JITConfigMinter, backend SlotLifecycleBackend) (*MultiRepoFleetPoller, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("fccompose: GitHub token is required for MultiRepoFleetPoller")
	}
	alloc, err := NewSlotAllocator(maxSlots)
	if err != nil {
		return nil, err
	}
	if minter == nil {
		minter = GitHubRESTJITMinter{Token: token}
	}
	if backend != nil {
		if kvmB, ok := backend.(*KVMFirecrackerSlotBackend); ok {
			p := &MultiRepoFleetPoller{
				BaseURL:    "https://api.github.com",
				Token:      token,
				Repos:      DefaultCodeRepoFleet(),
				Allocator:  alloc,
				Minter:     minter,
				Backend:    backend,
				GoldenDir:  goldenDir,
				WorkDir:    workDir,
				Client:     &http.Client{Timeout: 10 * time.Second},
				Now:        func() time.Time { return time.Now().UTC() },
				dispatched: make(map[int64]CISlotPlan),
			}
			kvmB.OnSlotExited = func(plan CISlotPlan) {
				p.Allocator.Release(plan.JobID, p.Now())
			}
			return p, nil
		}
	}
	return &MultiRepoFleetPoller{
		BaseURL:    "https://api.github.com",
		Token:      token,
		Repos:      DefaultCodeRepoFleet(),
		Allocator:  alloc,
		Minter:     minter,
		Backend:    backend,
		GoldenDir:  goldenDir,
		WorkDir:    workDir,
		Client:     &http.Client{Timeout: 10 * time.Second},
		Now:        func() time.Time { return time.Now().UTC() },
		dispatched: make(map[int64]CISlotPlan),
	}, nil
}

// PollOnce scans every configured code repo for queued self-hosted jobs and boots isolated Firecracker slots.
func (p *MultiRepoFleetPoller) PollOnce(ctx context.Context) ([]CISlotPlan, error) {
	var booted []CISlotPlan
	for _, repoCfg := range p.Repos {
		jobs, err := p.fetchQueuedJobs(ctx, repoCfg.Repo)
		if err != nil {
			return booted, err
		}
		for _, job := range jobs {
			if !jobMatchesRepoLabels(job.Labels, repoCfg.RunsOnLabels) && !jobMatchesRepoLabels(job.Labels, repoCfg.JITRunnerLabels) {
				continue
			}
			p.mu.Lock()
			_, already := p.dispatched[job.JobID]
			p.mu.Unlock()
			if already {
				continue
			}
			slot, err := p.Allocator.Acquire(job.JobID, repoCfg.Repo, p.Now())
			if err != nil {
				return booted, nil // All slots currently busy; remaining jobs stay safely queued in GitHub
			}
			jitLabels := LabelsForRepo(repoCfg.Repo)
			plan, err := BuildCISlotPlan(slot, job.JobID, job.RunID, repoCfg.Repo, jitLabels, p.GoldenDir, p.WorkDir, TopologyForRepo(repoCfg.Repo))
			if err != nil {
				p.Allocator.Release(job.JobID, p.Now())
				return booted, err
			}
			runnerName := fmt.Sprintf("fc-graviton-s%02d-job-%d-%d", slot, job.JobID, p.Now().Unix()%10000)
			jitToken, err := p.Minter.MintJITConfig(ctx, repoCfg.Repo, runnerName, jitLabels)
			if err != nil {
				p.Allocator.Release(job.JobID, p.Now())
				return booted, err
			}
			payload := JITRunnerPayload{
				Slot:             slot,
				JobID:            job.JobID,
				Repo:             repoCfg.Repo,
				RunnerName:       runnerName,
				Labels:           jitLabels,
				EncodedJITConfig: jitToken,
				Ephemeral:        true,
			}
			if p.Backend != nil {
				if err := p.Backend.BootSlot(ctx, plan, payload); err != nil {
					p.Allocator.Release(job.JobID, p.Now())
					return booted, err
				}
			}
			_ = p.Allocator.MarkRunning(slot)
			p.mu.Lock()
			p.dispatched[job.JobID] = plan
			p.mu.Unlock()
			booted = append(booted, plan)
		}
	}
	return booted, nil
}

// jobMatchesRepoLabels returns true when every label requested by jobLabels is provided by offeredLabels (and no macOS/windows label is requested).
func jobMatchesRepoLabels(jobLabels, offeredLabels []string) bool {
	if len(jobLabels) == 0 || len(offeredLabels) == 0 {
		return false
	}
	offered := make(map[string]bool, len(offeredLabels))
	for _, l := range offeredLabels {
		offered[strings.ToLower(l)] = true
	}
	for _, req := range jobLabels {
		if strings.EqualFold(req, "macOS") || strings.EqualFold(req, "windows") {
			return false
		}
		if !offered[strings.ToLower(req)] {
			return false
		}
	}
	return true
}

func (p *MultiRepoFleetPoller) fetchQueuedJobs(ctx context.Context, repo string) ([]QueuedWorkflowJob, error) {
	base := strings.TrimRight(p.BaseURL, "/")
	var runIDs []int64
	seenRun := make(map[int64]bool)
	for _, st := range []string{"queued", "in_progress"} {
		runsURL := fmt.Sprintf("%s/repos/%s/actions/runs?status=%s&per_page=10", base, repo, st)
		rawRuns, err := p.getJSON(ctx, runsURL)
		if err != nil {
			return nil, err
		}
		var runsResp struct {
			WorkflowRuns []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		if err := json.Unmarshal(rawRuns, &runsResp); err != nil {
			return nil, err
		}
		for _, r := range runsResp.WorkflowRuns {
			if !seenRun[r.ID] {
				seenRun[r.ID] = true
				runIDs = append(runIDs, r.ID)
			}
		}
	}
	var out []QueuedWorkflowJob
	for _, runID := range runIDs {
		jobsURL := fmt.Sprintf("%s/repos/%s/actions/runs/%d/jobs", base, repo, runID)
		rawJobs, err := p.getJSON(ctx, jobsURL)
		if err != nil {
			return nil, err
		}
		var jobsResp struct {
			Jobs []struct {
				ID     int64    `json:"id"`
				Name   string   `json:"name"`
				Status string   `json:"status"`
				Labels []string `json:"labels"`
			} `json:"jobs"`
		}
		if err := json.Unmarshal(rawJobs, &jobsResp); err != nil {
			return nil, err
		}
		for _, j := range jobsResp.Jobs {
			if j.Status == "queued" {
				out = append(out, QueuedWorkflowJob{
					Repo:   repo,
					RunID:  runID,
					JobID:  j.ID,
					Name:   j.Name,
					Labels: j.Labels,
				})
			}
		}
	}
	return out, nil
}

func (p *MultiRepoFleetPoller) getJSON(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fccompose: GET %s HTTP %d: %s", url, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

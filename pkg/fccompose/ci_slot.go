package fccompose

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// ServiceIDGHRunner is the Layer-4 ephemeral GitHub Actions JIT runner microVM in topology.ml.
	ServiceIDGHRunner int64 = 11
	// MaxCISlots is the maximum concurrent isolated CI job bridges on one Graviton .metal host.
	MaxCISlots int64 = 64
)

// FirecrackerDrive models an immutable rootfs or writable ephemeral scratch block device.
type FirecrackerDrive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
}

// FirecrackerNIC models a microVM TAP network interface attached to fcbr<slot>.
type FirecrackerNIC struct {
	IfaceID     string `json:"iface_id"`
	GuestMAC    string `json:"guest_mac"`
	HostDevName string `json:"host_dev_name"`
}

// FirecrackerSlotVMConfig extends FirecrackerVMConfig with block drives and per-slot TAP NICs.
type FirecrackerSlotVMConfig struct {
	BootSource struct {
		KernelImagePath string `json:"kernel_image_path"`
		BootArgs        string `json:"boot_args"`
	} `json:"boot-source"`
	Drives            []FirecrackerDrive `json:"drives"`
	NetworkInterfaces []FirecrackerNIC   `json:"network-interfaces"`
	MachineConfig     struct {
		VCPUCount  int64 `json:"vcpu_count"`
		MemSizeMiB int64 `json:"mem_size_mib"`
		SMT        bool  `json:"smt,omitempty"`
	} `json:"machine-config"`
	Vsock struct {
		GuestCID int64  `json:"guest_cid"`
		UDSPath  string `json:"uds_path"`
	} `json:"vsock"`
}

// CISlotNode describes one microVM (sibling service or ephemeral gh-runner) inside an isolated CI job slot.
type CISlotNode struct {
	ServiceID        int64  `json:"service_id"`
	Name             string `json:"name"`
	Layer            int64  `json:"layer"`
	IsRunner         bool   `json:"is_runner"`
	Port             int64  `json:"port"`
	GuestIP          string `json:"guest_ip"`
	TAPDevice        string `json:"tap_device"`
	GuestMAC         string `json:"guest_mac"`
	GuestCID         int64  `json:"guest_cid"`
	VsockPath        string `json:"vsock_path"`
	GoldenRootfsPath string `json:"golden_rootfs_path"`
	ScratchDrivePath string `json:"scratch_drive_path"`
	VMConfigPath     string `json:"vm_config_path"`
	PID              int    `json:"pid,omitempty"`
	// HealthScheme "tcp" means ready when the port accepts a connection.
	HealthScheme string `json:"health_scheme,omitempty"`
	// IdleMode records the zero-spin guest idle policy enforced for this sibling microVM (#21).
	IdleMode string `json:"idle_mode,omitempty"`
	// MemMiB overrides the role default guest memory when > 0.
	MemMiB int64 `json:"mem_mib,omitempty"`
	// CacheDrivePath, on the runner only, is a host block device or file attached read-write as
	// a third drive; the guest mounts it at /run/cache and sets FC_CACHE_DIR for the job.
	CacheDrivePath string `json:"cache_drive_path,omitempty"`
	// LangDrivePath, on the runner only, is a plain ext4 the guest mounts at /run/cache
	// when CacheDrivePath is empty. Language tool caches live on that mount.
	LangDrivePath string `json:"lang_drive_path,omitempty"`
	// RunnerDrivePath, on the runner only, is an ext4 image of GitHub's Actions runner attached
	// read-only as the last drive; the guest mounts it at /run/actions-runner.
	RunnerDrivePath string `json:"runner_drive_path,omitempty"`
}

// nodeLogPath is where the VMM's console output for a node is written.
func nodeLogPath(n CISlotNode) string {
	return filepath.Join(filepath.Dir(n.VMConfigPath), fmt.Sprintf("%s.log", n.Name))
}

// CISlotPlan holds the verified network, vsock, and multi-microVM execution plan for one CI job slot (#1, #3).
type CISlotPlan struct {
	Slot              int64        `json:"slot"`
	JobID             int64        `json:"job_id"`
	RunID             int64        `json:"run_id"`
	Repo              string       `json:"repo"`
	Labels            []string     `json:"labels"`
	BridgeName        string       `json:"bridge_name"`
	BridgeGatewayCIDR string       `json:"bridge_gateway_cidr"`
	SubnetCIDR        string       `json:"subnet_cidr"`
	IsolationRules    []string     `json:"isolation_rules"`
	Nodes             []CISlotNode `json:"nodes"`
}

// SingleVMRunnerTopology returns a 1-microVM topology (ephemeral gh-runner only) for pure unit/compiler repos.
func SingleVMRunnerTopology() []ServiceSpec {
	return []ServiceSpec{
		{ID: ServiceIDGHRunner, Name: "gh-runner", Layer: ServiceLayer(ServiceIDGHRunner)},
	}
}

// CITopology returns the multi-microVM CI job service DAG: sibling test services + Layer-4 ephemeral gh-runner (#3).
func CITopology() []ServiceSpec {
	base := []ServiceSpec{
		{ID: 0, Name: "microvm-kernel", Layer: ServiceLayer(0), Port: 8443, URL: "http://127.0.0.1:8443/", DependsOn: nil, IdleMode: DefaultSiblingProfile("microvm-kernel").IdleMode},
		{ID: 1, Name: "postgres", Layer: ServiceLayer(1), Port: 55432, URL: "postgres://postgres@127.0.0.1:55432/app?sslmode=disable", DependsOn: []string{"microvm-kernel"}, IdleMode: DefaultSiblingProfile("postgres").IdleMode},
		{ID: 2, Name: "chain-node", Layer: ServiceLayer(2), Port: 8545, URL: "http://127.0.0.1:8545/", DependsOn: []string{"microvm-kernel"}, IdleMode: DefaultSiblingProfile("chain-node").IdleMode},
		{ID: 3, Name: "migrate", Layer: ServiceLayer(3), Port: 0, URL: "(one-shot SQL migrations)", DependsOn: []string{"postgres"}, IdleMode: DefaultSiblingProfile("migrate").IdleMode},
		{ID: 4, Name: "api", Layer: ServiceLayer(4), Port: 3937, URL: "http://127.0.0.1:3937/", DependsOn: []string{"migrate"}, IdleMode: DefaultSiblingProfile("api").IdleMode},
		{ID: ServiceIDGHRunner, Name: "gh-runner", Layer: ServiceLayer(ServiceIDGHRunner), Port: 0, URL: "(ephemeral --jitconfig GitHub Actions runner)", DependsOn: []string{"api"}},
	}
	return base
}

// BuildCISlotPlan constructs a deterministic, isolated fcbr<slot> (172.16.<slot>.0/24) multi-microVM plan (#1, #3).
func BuildCISlotPlan(slot int64, jobID int64, runID int64, repo string, labels []string, goldenDir string, workDir string, specs []ServiceSpec) (CISlotPlan, error) {
	if !SlotValid(slot) {
		return CISlotPlan{}, fmt.Errorf("fccompose: invalid CI job slot %d (expected 1..%d)", slot, MaxCISlots)
	}
	if len(specs) == 0 {
		specs = CITopology()
	}
	if err := ValidateTopology(specs); err != nil {
		return CISlotPlan{}, err
	}
	oct := SlotSubnetOctet(slot)
	if oct < 1 {
		return CISlotPlan{}, fmt.Errorf("fccompose: failed to compute subnet octet for slot %d", slot)
	}
	bridge := fmt.Sprintf("fcbr%d", slot)
	gwCIDR := fmt.Sprintf("172.16.%d.1/24", oct)
	subnet := fmt.Sprintf("172.16.%d.0/24", oct)
	slotDir := filepath.Join(workDir, fmt.Sprintf("slot-%02d-job-%d", slot, jobID))

	rules := []string{
		fmt.Sprintf("ip link add name %s type bridge", bridge),
		fmt.Sprintf("ip addr add %s dev %s", gwCIDR, bridge),
		fmt.Sprintf("ip link set %s up", bridge),
		// Drop all cross-slot traffic between fcbr<slot> and every other fcbr* bridge (#1).
		fmt.Sprintf("iptables -I FORWARD -i %s -o fcbr+ ! -o %s -j DROP", bridge, bridge),
		// Block guest access to every link-local service, EC2 instance metadata (169.254.169.254) included.
		fmt.Sprintf("iptables -I FORWARD -i %s -d 169.254.0.0/16 -j DROP", bridge),
		// Block guest access to services on the host itself.
		fmt.Sprintf("iptables -I INPUT -i %s -j DROP", bridge),
	}

	ordered := BootOrder(specs)
	nodes := make([]CISlotNode, 0, len(ordered))
	hasRunner := false
	for _, s := range ordered {
		cid := SlotGuestCid(slot, s.ID)
		if cid < 3 {
			return CISlotPlan{}, fmt.Errorf("fccompose: invalid guest CID %d for slot=%d service=%d", cid, slot, s.ID)
		}
		hostOctet := 10 + s.ID
		ip := fmt.Sprintf("172.16.%d.%d", oct, hostOctet)
		// Linux IFNAMSIZ is 16 bytes (15 chars max): "tap-s64v11" is 10 chars.
		tap := fmt.Sprintf("tap-s%dv%d", slot, s.ID)
		mac := fmt.Sprintf("06:00:ac:10:%02x:%02x", oct, hostOctet)
		isRunner := s.ID == ServiceIDGHRunner
		if isRunner {
			hasRunner = true
		}
		vsockPath := filepath.Join(slotDir, fmt.Sprintf("%s.vsock", s.Name))
		if len(vsockPath) > 90 {
			vsockPath = filepath.Join("/tmp", fmt.Sprintf("fc-s%02d-j%d-%s.vsock", slot, jobID, s.Name))
		}
		image := s.Image
		if image == "" {
			image = s.Name
		}
		scheme := ""
		if strings.HasPrefix(s.HealthURL, "tcp://") {
			scheme = "tcp"
		}
		idleMode := s.IdleMode
		if !isRunner && idleMode == "" {
			idleMode = DefaultSiblingProfile(s.Name).IdleMode
		}
		nodes = append(nodes, CISlotNode{
			ServiceID:        s.ID,
			Name:             s.Name,
			Layer:            s.Layer,
			IsRunner:         isRunner,
			Port:             s.Port,
			GuestIP:          ip,
			TAPDevice:        tap,
			GuestMAC:         mac,
			GuestCID:         cid,
			VsockPath:        vsockPath,
			GoldenRootfsPath: filepath.Join(goldenDir, fmt.Sprintf("%s.ext4", image)),
			ScratchDrivePath: filepath.Join(slotDir, fmt.Sprintf("%s-scratch.ext4", s.Name)),
			VMConfigPath:     filepath.Join(slotDir, fmt.Sprintf("vm-%s.json", s.Name)),
			HealthScheme:     scheme,
			IdleMode:         idleMode,
			MemMiB:           s.MemMiB,
		})
	}
	if !hasRunner {
		return CISlotPlan{}, errors.New("fccompose: CI slot topology must include gh-runner (service ID 11)")
	}
	return CISlotPlan{
		Slot:              slot,
		JobID:             jobID,
		RunID:             runID,
		Repo:              repo,
		Labels:            append([]string(nil), labels...),
		BridgeName:        bridge,
		BridgeGatewayCIDR: gwCIDR,
		SubnetCIDR:        subnet,
		IsolationRules:    rules,
		Nodes:             nodes,
	}, nil
}

type slotLease struct {
	slot     int64
	jobID    int64
	repo     string
	state    State // StateStarting or StateRunning
	leasedAt time.Time
}

// SlotAllocator manages concurrent isolated CI job slots (1..maxSlots) on one Graviton .metal host (#1, #5).
type SlotAllocator struct {
	mu         sync.Mutex
	minSlot    int64
	maxSlots   int64
	leases     map[int64]slotLease
	jobToSlot  map[int64]int64
	lastIdleAt time.Time
}

// SetMinSlot restricts Acquire to allocate slots >= minSlot (for sharded host pollers).
// When minSlot exceeds maxSlots (e.g. -min-slot 4 -max-slots 1), maxSlots expands to minSlot
// so a single-slot shard at slot N never silently falls back to slot 1.
func (a *SlotAllocator) SetMinSlot(minSlot int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if SlotValid(minSlot) {
		a.minSlot = minSlot
		if a.maxSlots < minSlot {
			a.maxSlots = minSlot
		}
	}
}

// NewSlotAllocator constructs a thread-safe CI slot allocator bounded by SlotValid (1..64).
func NewSlotAllocator(maxSlots int64) (*SlotAllocator, error) {
	if !SlotValid(maxSlots) {
		return nil, fmt.Errorf("fccompose: maxSlots %d outside proved range 1..%d", maxSlots, MaxCISlots)
	}
	return &SlotAllocator{
		maxSlots:   maxSlots,
		leases:     make(map[int64]slotLease),
		jobToSlot:  make(map[int64]int64),
		lastIdleAt: time.Now().UTC(),
	}, nil
}

// Acquire reserves the lowest free slot and verifies SlotSubnetDisjoint against every active lease.
func (a *SlotAllocator) Acquire(jobID int64, repo string, now time.Time) (int64, error) {
	if jobID <= 0 {
		return 0, errors.New("fccompose: jobID must be positive")
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if existing, ok := a.jobToSlot[jobID]; ok {
		return existing, nil
	}
	startSlot := a.minSlot
	if startSlot < 1 {
		startSlot = 1
	}
	for candidate := startSlot; candidate <= a.maxSlots; candidate++ {
		if _, busy := a.leases[candidate]; busy {
			continue
		}
		for activeSlot := range a.leases {
			if !SlotSubnetDisjoint(candidate, activeSlot) {
				return 0, fmt.Errorf("fccompose: subnet collision between slot %d and active slot %d", candidate, activeSlot)
			}
		}
		a.leases[candidate] = slotLease{
			slot:     candidate,
			jobID:    jobID,
			repo:     repo,
			state:    StateStarting,
			leasedAt: now.UTC(),
		}
		a.jobToSlot[jobID] = candidate
		return candidate, nil
	}
	return 0, fmt.Errorf("fccompose: all %d CI slots are currently busy", a.maxSlots)
}

// MarkRunning transitions an acquired slot from Starting to Running once all microVMs pass layer checks.
func (a *SlotAllocator) MarkRunning(slot int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	lease, ok := a.leases[slot]
	if !ok {
		return fmt.Errorf("fccompose: slot %d is not leased", slot)
	}
	if !TransitionAllowed(int64(lease.state), int64(StateRunning)) {
		return fmt.Errorf("fccompose: illegal slot transition %s -> running", lease.state)
	}
	lease.state = StateRunning
	a.leases[slot] = lease
	return nil
}

// Release frees the slot held by jobID and stamps lastIdleAt when all slots drain to zero.
func (a *SlotAllocator) Release(jobID int64, now time.Time) (int64, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	slot, ok := a.jobToSlot[jobID]
	if !ok {
		return 0, false
	}
	delete(a.jobToSlot, jobID)
	delete(a.leases, slot)
	if len(a.leases) == 0 {
		a.lastIdleAt = now.UTC()
	}
	return slot, true
}

// Counts returns (activeRunningSlots, startingSlots, idleSeconds) for IdleDrainSafe evaluation.
func (a *SlotAllocator) Counts(now time.Time) (int64, int64, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var running, starting int64
	for _, l := range a.leases {
		if l.state == StateStarting {
			starting++
		} else {
			running++
		}
	}
	if running > 0 || starting > 0 {
		return running, starting, 0
	}
	secs := int64(now.UTC().Sub(a.lastIdleAt).Seconds())
	if secs < 0 {
		secs = 0
	}
	return 0, 0, secs
}

// WriteSlotVMConfigs writes immutable-rootfs + ephemeral-scratch Firecracker JSON configs for every node in plan.
func WriteSlotVMConfigs(plan CISlotPlan, kernelPath string, vcpu int64, memMiB int64) error {
	if !VmConfigValid(vcpu, memMiB, 3) {
		return fmt.Errorf("fccompose: invalid microVM sizing (vcpu=%d mem_mib=%d)", vcpu, memMiB)
	}
	siblingsCount := len(plan.Nodes) - 1
	for _, n := range plan.Nodes {
		if err := os.MkdirAll(filepath.Dir(n.VMConfigPath), 0o755); err != nil {
			return err
		}
		_ = os.WriteFile(filepath.Join(filepath.Dir(n.VMConfigPath), ".metadata_never_index"), nil, 0o644)
		var cfg FirecrackerSlotVMConfig
		cfg.BootSource.KernelImagePath = kernelPath
		cfg.BootSource.BootArgs = fmt.Sprintf(
			"console=ttyS0 console=ttyAMA0 reboot=k panic=1 pci=off init=/sbin/fc-init fc.slot=%d fc.service=%s fc.ip=%s fc.gw=172.16.%d.1 fc.port=%d fc.cid=%d fc.siblings=%d",
			plan.Slot, n.Name, n.GuestIP, plan.Slot, n.Port, n.GuestCID, siblingsCount,
		)
		if !n.IsRunner {
			// Every sibling microVM boots with quieted kernel serial output and explicit zero-spin
			// idle policy so serial emulation and background timers never burn host vCPU (#21).
			idleMode := n.IdleMode
			if idleMode == "" {
				idleMode = DefaultSiblingProfile(n.Name).IdleMode
			}
			cfg.BootSource.BootArgs = "quiet " + cfg.BootSource.BootArgs + " fc.idle=" + idleMode
		}
		if svc := siblingAddrs(plan); n.IsRunner && svc != "" {
			cfg.BootSource.BootArgs += " fc.svc=" + svc
		}
		cfg.Drives = []FirecrackerDrive{
			{DriveID: "rootfs", PathOnHost: n.GoldenRootfsPath, IsRootDevice: true, IsReadOnly: true},
			{DriveID: "scratch", PathOnHost: n.ScratchDrivePath, IsRootDevice: false, IsReadOnly: false},
		}
		if n.IsRunner && n.CacheDrivePath != "" {
			cfg.Drives = append(cfg.Drives, FirecrackerDrive{DriveID: "cache", PathOnHost: n.CacheDrivePath, IsRootDevice: false, IsReadOnly: false})
		} else if n.IsRunner && n.LangDrivePath != "" {
			// The guest already mounts the third drive at /run/cache. The language
			// disk takes that slot only when the other cache drive is not attached.
			cfg.Drives = append(cfg.Drives, FirecrackerDrive{DriveID: "lang", PathOnHost: n.LangDrivePath, IsRootDevice: false, IsReadOnly: false})
		}
		if n.IsRunner && n.RunnerDrivePath != "" {
			// Drives appear in the guest in this order: vda, vdb, vdc and so on.
			cfg.BootSource.BootArgs += fmt.Sprintf(" fc.runner=vd%c", 'a'+len(cfg.Drives))
			cfg.Drives = append(cfg.Drives, FirecrackerDrive{DriveID: "runner", PathOnHost: n.RunnerDrivePath, IsRootDevice: false, IsReadOnly: true})
		}
		cfg.NetworkInterfaces = []FirecrackerNIC{
			{IfaceID: "eth0", GuestMAC: n.GuestMAC, HostDevName: n.TAPDevice},
		}
		nodeVCPU := int64(1)
		nodeMem := memMiB
		if n.IsRunner {
			nodeVCPU = vcpu
		} else if n.Name == "postgres" {
			if nodeMem > 512 {
				nodeMem = 512
			}
		} else {
			if nodeMem > 128 {
				nodeMem = 128
			}
		}
		if !n.IsRunner && n.MemMiB > 0 {
			nodeMem = n.MemMiB
		}
		cfg.MachineConfig.VCPUCount = nodeVCPU
		cfg.MachineConfig.MemSizeMiB = nodeMem
		cfg.Vsock.GuestCID = n.GuestCID
		cfg.Vsock.UDSPath = n.VsockPath

		raw, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(n.VMConfigPath, append(raw, '\n'), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// WipeSlotEphemeralArtifacts deletes per-job scratch block images, vsock UDS files, and slot directory on teardown.
func WipeSlotEphemeralArtifacts(plan CISlotPlan) error {
	var slotDir string
	for _, n := range plan.Nodes {
		_ = os.Remove(n.ScratchDrivePath)
		_ = os.Remove(n.VsockPath)
		_ = os.Remove(n.VMConfigPath)
		if slotDir == "" && n.VMConfigPath != "" {
			slotDir = filepath.Dir(n.VMConfigPath)
		}
	}
	if slotDir != "" {
		_ = os.RemoveAll(slotDir)
	}
	return nil
}

// FormatCISlotPlan prints a human-readable execution summary of an isolated CI job slot.
func FormatCISlotPlan(plan CISlotPlan) string {
	var b []byte
	b = append(b, fmt.Sprintf("\n=== fc-compose v0.4 Ephemeral CI Job Slot #%d (%s · job=%d) ===\n", plan.Slot, plan.Repo, plan.JobID)...)
	b = append(b, fmt.Sprintf("Bridge & Subnet : %s (%s · gateway %s)\n", plan.BridgeName, plan.SubnetCIDR, plan.BridgeGatewayCIDR)...)
	for _, n := range plan.Nodes {
		role := "service"
		if n.IsRunner {
			role = "jit-runner"
		}
		b = append(b, fmt.Sprintf("  [L%d] %-15s %-10s ip=%-14s tap=%-10s cid=%-4d rootfs=ro+scratch\n",
			n.Layer, n.Name, role, n.GuestIP, n.TAPDevice, n.GuestCID)...)
	}
	return string(b) + "\n"
}

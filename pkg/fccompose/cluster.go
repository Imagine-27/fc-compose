package fccompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// HealthProber checks whether a booted microVM service is ready before advancing to the next DAG layer.
type HealthProber interface {
	Probe(ctx context.Context, spec ServiceSpec) error
}

// NetHealthProber performs real HTTP GET (for http:// HealthURL) or TCP dial checks on local ports.
type NetHealthProber struct {
	Client *http.Client
}

func (p NetHealthProber) Probe(ctx context.Context, spec ServiceSpec) error {
	if spec.Port == 0 && spec.HealthURL == "" {
		return nil // one-shot / background service with no listening port
	}
	if strings.HasPrefix(spec.HealthURL, "http://") || strings.HasPrefix(spec.HealthURL, "https://") {
		c := p.Client
		if c == nil {
			c = &http.Client{Timeout: 2 * time.Second}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.HealthURL, nil)
		if err != nil {
			return err
		}
		resp, err := c.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return nil
		}
		return fmt.Errorf("fccompose: health probe %s returned HTTP %d", spec.HealthURL, resp.StatusCode)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", spec.Port)
	if strings.HasPrefix(spec.HealthURL, "tcp://") {
		addr = strings.TrimPrefix(spec.HealthURL, "tcp://")
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

// ClusterNodeState records the runtime status of a single microVM in a multi-VM cluster.
type ClusterNodeState struct {
	ID           int64       `json:"id"`
	Name         string      `json:"name"`
	Layer        int64       `json:"layer"`
	GuestCID     int64       `json:"guest_cid"`
	Port         int64       `json:"port"`
	URL          string      `json:"url"`
	PID          int         `json:"pid"`
	State        State       `json:"state"`
	StateName    string      `json:"state_name"`
	VMConfigPath string      `json:"vm_config_path"`
	VsockPath    string      `json:"vsock_path"`
	LogPath      string      `json:"log_path"`
	Healthy      bool        `json:"healthy"`
	Runtime      RuntimeMode `json:"runtime"`
}

// ClusterState persists the full multi-VM cluster topology state in build/firecracker/cluster-state.json.
type ClusterState struct {
	Arch           Arch               `json:"arch"`
	Runtime        RuntimeMode        `json:"runtime"`
	KernelPath     string             `json:"kernel_path"`
	KernelSHA256   string             `json:"kernel_sha256"`
	ZeroCloud      bool               `json:"zero_cloud"`
	Nodes          []ClusterNodeState `json:"nodes"`
	UpdatedAtRFC33 string             `json:"updated_at"`
}

// ClusterOrchestrator boots and tears down multiple Firecracker microVMs in verified topological DAG order.
type ClusterOrchestrator struct {
	Orch         *Orchestrator
	Prober       HealthProber
	ProbeTimeout time.Duration
	ProbeTick    time.Duration
}

// NewClusterOrchestrator creates a multi-VM orchestrator with real network health probing.
func NewClusterOrchestrator(cfg Config) *ClusterOrchestrator {
	return &ClusterOrchestrator{
		Orch:         NewOrchestrator(cfg),
		Prober:       NetHealthProber{},
		ProbeTimeout: 10 * time.Second,
		ProbeTick:    150 * time.Millisecond,
	}
}

func (c *ClusterOrchestrator) statePath() string {
	return filepath.Join(c.Orch.Cfg.BuildDir, "cluster-state.json")
}

func (c *ClusterOrchestrator) saveClusterState(st ClusterState) error {
	st.UpdatedAtRFC33 = time.Now().UTC().Format(time.RFC3339)
	raw, _ := json.MarshalIndent(st, "", "  ")
	return os.WriteFile(c.statePath(), append(raw, '\n'), 0o644)
}

func (c *ClusterOrchestrator) loadClusterState() (ClusterState, error) {
	raw, err := os.ReadFile(c.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return ClusterState{Arch: c.Orch.Cfg.Arch, ZeroCloud: true}, nil
	}
	if err != nil {
		return ClusterState{}, err
	}
	var st ClusterState
	if err := json.Unmarshal(raw, &st); err != nil {
		return ClusterState{}, err
	}
	return st, nil
}

func (c *ClusterOrchestrator) writeNodeVMConfig(spec ServiceSpec, kernelPath string, guestCID int64, vsockPath string) (string, error) {
	vmCfg := FirecrackerVMConfig{}
	vmCfg.BootSource.KernelImagePath = kernelPath
	if c.Orch.Cfg.Arch == ArchARM64 {
		vmCfg.BootSource.BootArgs = fmt.Sprintf("console=ttyAMA0 reboot=k panic=1 fc.service=%s", spec.Name)
	} else {
		vmCfg.BootSource.BootArgs = fmt.Sprintf("console=ttyS0 reboot=k panic=1 pci=off fc.service=%s", spec.Name)
	}
	vmCfg.MachineConfig.VCPUCount = c.Orch.Cfg.VCPU
	vmCfg.MachineConfig.MemSizeMiB = c.Orch.Cfg.MemMiB
	vmCfg.Vsock.GuestCID = guestCID
	vmCfg.Vsock.UDSPath = vsockPath

	path := filepath.Join(c.Orch.Cfg.BuildDir, fmt.Sprintf("vm-%s-%s.json", spec.Name, c.Orch.Cfg.Arch))
	raw, _ := json.MarshalIndent(vmCfg, "", "  ")
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func (c *ClusterOrchestrator) waitHealthy(ctx context.Context, spec ServiceSpec) error {
	if c.Prober == nil {
		return nil
	}
	timeout := c.ProbeTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	tick := c.ProbeTick
	if tick <= 0 {
		tick = 50 * time.Millisecond
	}
	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var lastErr error
	for {
		if err := c.Prober.Probe(deadlineCtx, spec); err == nil {
			return nil
		} else {
			lastErr = err
		}
		select {
		case <-deadlineCtx.Done():
			return fmt.Errorf("fccompose: service %s failed health probe: %w", spec.Name, lastErr)
		case <-time.After(tick):
		}
	}
}

// ClusterUp validates the topology via OCaml predicates, boots each layer in strict topological order,
// enforces health probes between layers, and rolls back in reverse DAG order on any failure.
func (c *ClusterOrchestrator) ClusterUp(ctx context.Context, specs []ServiceSpec) (ClusterState, error) {
	if err := ValidateTopology(specs); err != nil {
		return ClusterState{}, err
	}
	manifest, err := PrepareManifest(c.Orch.Cfg)
	if err != nil {
		return ClusterState{}, err
	}
	mode, bin, err := c.Orch.DetectRuntime()
	if err != nil {
		return ClusterState{}, err
	}

	ordered := BootOrder(specs)
	started := make([]ClusterNodeState, 0, len(ordered))
	healthyLayer := int64(-1)
	curLayer := int64(-1)

	rollback := func() {
		for i := len(started) - 1; i >= 0; i-- {
			if started[i].PID > 0 {
				_ = c.Orch.Runner.KillProcess(started[i].PID)
			}
			if started[i].VsockPath != "" {
				_ = os.Remove(started[i].VsockPath)
			}
		}
	}

	for _, spec := range ordered {
		if curLayer >= 0 && spec.Layer > curLayer {
			healthyLayer = curLayer
		}
		if !CanBootInLayer(spec.ID, healthyLayer) {
			rollback()
			return ClusterState{}, fmt.Errorf("fccompose: layer gate refused %s (layer %d, healthy_layer=%d)", spec.Name, spec.Layer, healthyLayer)
		}
		curLayer = spec.Layer

		guestCID := c.Orch.Cfg.GuestCID + spec.ID
		vsockPath := filepath.Join(os.TempDir(), fmt.Sprintf("fc-compose-%s-%s.vsock", spec.Name, c.Orch.Cfg.Arch))
		vmCfgPath, err := c.writeNodeVMConfig(spec, manifest.Kernels[0].Path, guestCID, vsockPath)
		if err != nil {
			rollback()
			return ClusterState{}, err
		}
		nodeManifest := manifest
		nodeManifest.VMConfigPath = vmCfgPath
		nodeLog := filepath.Join(c.Orch.Cfg.BuildDir, fmt.Sprintf("microvm-%s.log", spec.Name))
		env := []string{
			"FC_ZERO_CLOUD=1",
			"FC_SERVICE_NAME=" + spec.Name,
			fmt.Sprintf("FC_SERVICE_LAYER=%d", spec.Layer),
		}
		pid, err := c.Orch.Runner.StartDetached(bin, c.Orch.BuildLaunchArgs(mode, nodeManifest), nodeLog, env)
		if err != nil {
			rollback()
			return ClusterState{}, fmt.Errorf("fccompose: start %s: %w", spec.Name, err)
		}
		node := ClusterNodeState{
			ID:           spec.ID,
			Name:         spec.Name,
			Layer:        spec.Layer,
			GuestCID:     guestCID,
			Port:         spec.Port,
			URL:          spec.URL,
			PID:          pid,
			State:        StateRunning,
			StateName:    StateRunning.String(),
			VMConfigPath: vmCfgPath,
			VsockPath:    vsockPath,
			LogPath:      nodeLog,
			Runtime:      mode,
		}
		started = append(started, node)

		if err := c.waitHealthy(ctx, spec); err != nil {
			rollback()
			return ClusterState{}, err
		}
		started[len(started)-1].Healthy = true
	}

	st := ClusterState{
		Arch:         c.Orch.Cfg.Arch,
		Runtime:      mode,
		KernelPath:   manifest.Kernels[0].Path,
		KernelSHA256: manifest.Kernels[0].SHA256,
		ZeroCloud:    true,
		Nodes:        started,
	}
	if err := c.saveClusterState(st); err != nil {
		return ClusterState{}, err
	}
	return st, nil
}

// ClusterDown stops all running cluster microVMs in exact reverse topological DAG order (Layer 4 -> Layer 0).
func (c *ClusterOrchestrator) ClusterDown() (ClusterState, error) {
	cur, err := c.loadClusterState()
	if err != nil {
		return ClusterState{}, err
	}
	byID := make(map[int64]ClusterNodeState, len(cur.Nodes))
	specs := make([]ServiceSpec, 0, len(cur.Nodes))
	for _, n := range cur.Nodes {
		byID[n.ID] = n
		specs = append(specs, ServiceSpec{ID: n.ID, Name: n.Name, Layer: n.Layer, Port: n.Port, URL: n.URL})
	}
	stoppedNodes := make([]ClusterNodeState, 0, len(cur.Nodes))
	for _, s := range TeardownOrder(specs) {
		n := byID[s.ID]
		if n.PID > 0 && c.Orch.Runner.ProcessAlive(n.PID) {
			if err := c.Orch.Runner.KillProcess(n.PID); err != nil {
				return ClusterState{}, fmt.Errorf("fccompose: stop %s (pid %d): %w", n.Name, n.PID, err)
			}
		}
		if n.VsockPath != "" {
			_ = os.Remove(n.VsockPath)
		}
		n.PID = 0
		n.Healthy = false
		n.State = StateStopped
		n.StateName = StateStopped.String()
		stoppedNodes = append(stoppedNodes, n)
	}
	cur.Nodes = stoppedNodes
	if err := c.saveClusterState(cur); err != nil {
		return ClusterState{}, err
	}
	return cur, nil
}

// ClusterStatus inspects live PIDs for every microVM in the cluster.
func (c *ClusterOrchestrator) ClusterStatus() (ClusterState, error) {
	cur, err := c.loadClusterState()
	if err != nil {
		return ClusterState{}, err
	}
	changed := false
	for i := range cur.Nodes {
		if cur.Nodes[i].State == StateRunning && !c.Orch.Runner.ProcessAlive(cur.Nodes[i].PID) {
			cur.Nodes[i].State = StateStopped
			cur.Nodes[i].StateName = StateStopped.String()
			cur.Nodes[i].PID = 0
			cur.Nodes[i].Healthy = false
			changed = true
		}
	}
	if changed {
		_ = c.saveClusterState(cur)
	}
	return cur, nil
}

// InitWorkspace creates a zero-YAML starter workspace with Spotlight-muted build dir and a Go topology template.
func InitWorkspace(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", errors.New("fccompose: init directory is required")
	}
	fcDir := filepath.Join(dir, "build", "firecracker")
	if err := os.MkdirAll(fcDir, 0o755); err != nil {
		return "", err
	}
	_ = os.WriteFile(filepath.Join(fcDir, ".metadata_never_index"), nil, 0o644)

	guidePath := filepath.Join(dir, "fc-compose.quickstart.txt")
	guide := `# fc-compose v0.2 Quickstart (Zero YAML, Pure Go)
#
# Option A — Standard AWS Firecracker Linux Kernel (x86_64 or arm64):
#   Download an official Firecracker CI kernel from:
#     https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md
#   Place vmlinux.bin (amd64) or Image (arm64) in ./build/firecracker/
#
# Option B — Zero-Linux SPARK OCaml Microkernel (sgyal-os):
#   Point -kernel-dir to ~/sgyal-os/build/firecracker
#
# Commands:
#   fc-compose plan
#   fc-compose prepare -kernel-dir ./build/firecracker
#   fc-compose cluster-up -kernel-dir ./build/firecracker
#   fc-compose cluster-status
#   fc-compose cluster-down
`
	if err := os.WriteFile(guidePath, []byte(guide), 0o644); err != nil {
		return "", err
	}
	return guidePath, nil
}

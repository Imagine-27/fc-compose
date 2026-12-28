package fccompose

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Arch identifies the target Firecracker microVM CPU architecture.
type Arch string

const (
	ArchARM64 Arch = "arm64"
	ArchAMD64 Arch = "amd64"
)

// State mirrors the lifted OCaml lifecycle states in lifecycle.ml.
type State int64

const (
	StateStopped  State = 0
	StateStarting State = 1
	StateRunning  State = 2
	StateStopping State = 3
	StateFailed   State = 4
)

func (s State) String() string {
	switch s {
	case StateStopped:
		return "stopped"
	case StateStarting:
		return "starting"
	case StateRunning:
		return "running"
	case StateStopping:
		return "stopping"
	case StateFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// KernelArtifact records a SHA-256-verified Firecracker kernel image.
type KernelArtifact struct {
	Arch        Arch   `json:"arch"`
	Path        string `json:"path"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	HeaderCheck string `json:"header_check"`
}

// FirecrackerVMConfig matches the AWS Firecracker --config-file JSON schema.
type FirecrackerVMConfig struct {
	BootSource struct {
		KernelImagePath string `json:"kernel_image_path"`
		BootArgs        string `json:"boot_args"`
	} `json:"boot-source"`
	Drives        []FirecrackerDrive `json:"drives,omitempty"`
	MachineConfig struct {
		VCPUCount  int64 `json:"vcpu_count"`
		MemSizeMiB int64 `json:"mem_size_mib"`
		SMT        bool  `json:"smt,omitempty"`
	} `json:"machine-config"`
	Vsock struct {
		GuestCID int64  `json:"guest_cid"`
		UDSPath  string `json:"uds_path"`
	} `json:"vsock"`
}

// BuildManifest is emitted into build/firecracker/manifest.json.
type BuildManifest struct {
	KernelDir        string           `json:"kernel_dir"`
	Arch             Arch             `json:"arch"`
	VCPU             int64            `json:"vcpu"`
	MemMiB           int64            `json:"mem_mib"`
	GuestCID         int64            `json:"guest_cid"`
	VsockPath        string           `json:"vsock_path"`
	VMConfigPath     string           `json:"vm_config_path"`
	RootfsPath       string           `json:"rootfs_path,omitempty"`
	PostgresDataMode string           `json:"postgres_data_mode"`
	ZeroCloud        bool             `json:"zero_cloud"`
	Kernels          []KernelArtifact `json:"kernels"`
}

// Config configures Firecracker microVM preparation and orchestration.
type Config struct {
	KernelDir          string
	BuildDir           string
	RootfsPath         string
	LocalDriveStageDir string
	ProcMounts         string
	Arch               Arch
	VCPU               int64
	MemMiB             int64
	GuestCID           int64
	VsockPath          string
	PostgresDataMode   string // "persistent" or "ephemeral"
	IsProd             bool
	CloudLiveCalls     bool
}

// DefaultConfig returns safe local zero-cloud defaults.
func DefaultConfig(workDir string) Config {
	home, _ := os.UserHomeDir()
	kdir := os.Getenv("FC_KERNEL_DIR")
	if kdir == "" {
		kdir = filepath.Join(home, "sgyal-os", "build", "firecracker")
	}
	arch := Arch(os.Getenv("FC_ARCH"))
	if arch == "" {
		arch = ArchARM64
	}
	return Config{
		KernelDir:        kdir,
		BuildDir:         filepath.Join(workDir, "build", "firecracker"),
		Arch:             arch,
		VCPU:             2,
		MemMiB:           512,
		GuestCID:         3,
		VsockPath:        filepath.Join(os.TempDir(), fmt.Sprintf("fc-compose-%s.vsock", arch)),
		PostgresDataMode: "persistent",
		IsProd:           false,
		CloudLiveCalls:   false,
	}
}

// ArchCode maps Arch to the lifted OCaml arch_code (0=arm64, 1=amd64, -1=invalid).
func ArchCode(a Arch) int64 {
	switch a {
	case ArchARM64:
		return 0
	case ArchAMD64:
		return 1
	default:
		return -1
	}
}

// KernelPath locates the ARM64 Image or amd64 PVH ELF inside KernelDir.
func (c Config) KernelPath(arch Arch) string {
	candidates := map[Arch][]string{
		ArchARM64: {"sgyal-os-arm64.Image", "vmlinux-arm64.Image", "Image"},
		ArchAMD64: {"sgyal-os-amd64.elf", "vmlinux.bin", "vmlinux"},
	}[arch]
	for _, name := range candidates {
		p := filepath.Join(c.KernelDir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if len(candidates) > 0 {
		return filepath.Join(c.KernelDir, candidates[0])
	}
	return ""
}

// Validate checks Config against Tier-1 lifted OCaml predicates.
func (c Config) Validate() error {
	if ArchCode(c.Arch) < 0 {
		return fmt.Errorf("fccompose: unsupported arch %q (expected arm64 or amd64)", c.Arch)
	}
	if !VmConfigValid(c.VCPU, c.MemMiB, c.GuestCID) {
		return fmt.Errorf("fccompose: invalid VM config (vcpu=%d mem_mib=%d guest_cid=%d)", c.VCPU, c.MemMiB, c.GuestCID)
	}
	if !ZeroCloudSafe(c.IsProd, c.CloudLiveCalls, true) {
		return errors.New("fccompose: refused — zero-cloud local dev invariant violated")
	}
	if c.PostgresDataMode != "persistent" && c.PostgresDataMode != "ephemeral" {
		return fmt.Errorf("fccompose: invalid postgres_data_mode %q", c.PostgresDataMode)
	}
	if strings.TrimSpace(c.BuildDir) == "" {
		return errors.New("fccompose: build_dir is required")
	}
	return nil
}

// VerifyKernelImage inspects a Firecracker kernel image and validates its header via OCaml KernelHeaderValid.
func VerifyKernelImage(arch Arch, path string) (KernelArtifact, error) {
	code := ArchCode(arch)
	if code < 0 {
		return KernelArtifact{}, fmt.Errorf("fccompose: unsupported arch %q", arch)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return KernelArtifact{}, fmt.Errorf("fccompose: read kernel %s: %w", path, err)
	}
	hasARM64Magic := len(raw) >= 60 && bytes.Equal(raw[56:60], []byte{'A', 'R', 'M', 0x64})
	hasXenPVH := len(raw) >= 4 && bytes.Equal(raw[:4], []byte{0x7f, 'E', 'L', 'F'}) && bytes.Contains(raw, []byte("Xen"))
	if !KernelHeaderValid(code, hasARM64Magic, hasXenPVH) {
		return KernelArtifact{}, fmt.Errorf("fccompose: kernel %s failed %s header validation", path, arch)
	}
	sum := sha256.Sum256(raw)
	desc := "ARM64 Linux Image magic ARM\\x64 at +0x38"
	if arch == ArchAMD64 {
		desc = "ELF64 + XEN_ELFNOTE_PHYS32_ENTRY (PVH)"
	}
	return KernelArtifact{
		Arch:        arch,
		Path:        path,
		SHA256:      hex.EncodeToString(sum[:]),
		SizeBytes:   int64(len(raw)),
		HeaderCheck: desc,
	}, nil
}

// PrepareManifest verifies Firecracker kernels, writes vm-<arch>.json, and emits manifest.json.
func PrepareManifest(cfg Config) (BuildManifest, error) {
	if err := cfg.Validate(); err != nil {
		return BuildManifest{}, err
	}
	if err := os.MkdirAll(cfg.BuildDir, 0o755); err != nil {
		return BuildManifest{}, fmt.Errorf("fccompose: mkdir %s: %w", cfg.BuildDir, err)
	}
	_ = os.WriteFile(filepath.Join(cfg.BuildDir, ".metadata_never_index"), nil, 0o644)

	primaryPath := cfg.KernelPath(cfg.Arch)
	primaryArt, err := VerifyKernelImage(cfg.Arch, primaryPath)
	if err != nil {
		return BuildManifest{}, err
	}
	kernels := []KernelArtifact{primaryArt}

	otherArch := ArchAMD64
	if cfg.Arch == ArchAMD64 {
		otherArch = ArchARM64
	}
	otherPath := cfg.KernelPath(otherArch)
	if _, statErr := os.Stat(otherPath); statErr == nil {
		otherArt, verErr := VerifyKernelImage(otherArch, otherPath)
		if verErr != nil {
			return BuildManifest{}, verErr
		}
		kernels = append(kernels, otherArt)
	}

	localRootfs := ""
	if strings.TrimSpace(cfg.RootfsPath) != "" {
		mounts := cfg.ProcMounts
		if mounts == "" {
			mounts = ReadHostProcMounts()
		}
		stageDir := strings.TrimSpace(cfg.LocalDriveStageDir)
		if stageDir == "" {
			stageDir = filepath.Join(cfg.BuildDir, "local-golden")
			if IsSharedOrNetworkFSType(MountFSTypeForPath(stageDir, mounts)) {
				stageDir = filepath.Join(os.TempDir(), "fc-compose-local-golden")
			}
		}
		var stageErr error
		localRootfs, _, stageErr = StageReadOnlyExt4Local(cfg.RootfsPath, stageDir, mounts)
		if stageErr != nil {
			return BuildManifest{}, stageErr
		}
	}

	vmCfg := FirecrackerVMConfig{}
	vmCfg.BootSource.KernelImagePath = primaryPath
	if cfg.Arch == ArchARM64 {
		vmCfg.BootSource.BootArgs = "console=ttyAMA0 reboot=k panic=1"
	} else {
		vmCfg.BootSource.BootArgs = "console=ttyS0 reboot=k panic=1 pci=off"
	}
	if localRootfs != "" {
		vmCfg.Drives = []FirecrackerDrive{
			{DriveID: "rootfs", PathOnHost: localRootfs, IsRootDevice: true, IsReadOnly: true},
		}
	}
	vmCfg.MachineConfig.VCPUCount = cfg.VCPU
	vmCfg.MachineConfig.MemSizeMiB = cfg.MemMiB
	vmCfg.Vsock.GuestCID = cfg.GuestCID
	vmCfg.Vsock.UDSPath = cfg.VsockPath

	vmCfgPath := filepath.Join(cfg.BuildDir, fmt.Sprintf("vm-%s.json", cfg.Arch))
	vmBytes, _ := json.MarshalIndent(vmCfg, "", "  ")
	if err := os.WriteFile(vmCfgPath, append(vmBytes, '\n'), 0o644); err != nil {
		return BuildManifest{}, fmt.Errorf("fccompose: write %s: %w", vmCfgPath, err)
	}

	manifest := BuildManifest{
		KernelDir:        cfg.KernelDir,
		Arch:             cfg.Arch,
		VCPU:             cfg.VCPU,
		MemMiB:           cfg.MemMiB,
		GuestCID:         cfg.GuestCID,
		VsockPath:        cfg.VsockPath,
		VMConfigPath:     vmCfgPath,
		RootfsPath:       localRootfs,
		PostgresDataMode: cfg.PostgresDataMode,
		ZeroCloud:        true,
		Kernels:          kernels,
	}
	mBytes, _ := json.MarshalIndent(manifest, "", "  ")
	manifestPath := filepath.Join(cfg.BuildDir, "manifest.json")
	if err := os.WriteFile(manifestPath, append(mBytes, '\n'), 0o644); err != nil {
		return BuildManifest{}, fmt.Errorf("fccompose: write %s: %w", manifestPath, err)
	}
	return manifest, nil
}

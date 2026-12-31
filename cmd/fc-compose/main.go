package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Imagine-27/fc-compose/pkg/fccompose"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func printRuntimeSummary(w io.Writer, st fccompose.RuntimeState) {
	ep := st.Endpoints
	if ep.KernelURL == "" {
		ep = fccompose.DefaultEndpoints(st.LogPath)
	}
	fmt.Fprintf(w, "\n=== fc-compose v0.5 · Zero-YAML Firecracker MicroVM Stack ===\n")
	fmt.Fprintf(w, "State          : %s (runtime=%s arch=%s pid=%d zero_cloud=%v halt_poll_zeroed=%v)\n", st.StateName, st.Runtime, st.Arch, st.PID, st.ZeroCloud, st.KVMHaltPollZeroed)
	fmt.Fprintf(w, "Web App        : %s\n", ep.WebAppURL)
	fmt.Fprintf(w, "Admin Console  : %s\n", ep.AdminConsoleURL)
	fmt.Fprintf(w, "API            : %s (health: %s)\n", ep.APIURL, ep.APIHealthURL)
	fmt.Fprintf(w, "Notary         : %s\n", ep.NotaryURL)
	fmt.Fprintf(w, "Edge Gateway   : %s\n", ep.EdgeGatewayURL)
	fmt.Fprintf(w, "Explorer       : %s\n", ep.ExplorerURL)
	fmt.Fprintf(w, "MicroVM Kernel : %s\n", ep.KernelURL)
	fmt.Fprintf(w, "Postgres DSN   : %s\n\n", ep.PostgresDSN)
	fmt.Fprint(w, fccompose.FormatServiceEndpointMap(fccompose.BuildRuntimeEndpointRows(st)))
	fmt.Fprintf(w, "Serial Logs    : make logs  (%s)\n", ep.LogFile)
	fmt.Fprintf(w, "Stop Stack     : make down\n\n")
}

func printClusterSummary(w io.Writer, st fccompose.ClusterState) {
	fmt.Fprintf(w, "\n=== fc-compose v0.5 Multi-MicroVM Cluster (%s · %s · zero_cloud=%v · halt_poll_zeroed=%v) ===\n", st.Runtime, st.Arch, st.ZeroCloud, st.KVMHaltPollZeroed)
	fmt.Fprint(w, fccompose.FormatServiceEndpointMap(fccompose.BuildClusterEndpointRows(st)))
	fmt.Fprintf(w, "Stop Cluster   : make cluster-down\n\n")
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: fc-compose <init|plan|prepare|up|down|status|logs|smoke|cluster-up|cluster-down|cluster-status|ci-plan|ci-cfn|ci-cutover|ci-fleet|ci-smoke|ci-exec|ci-daemon> [flags]")
		return 2
	}
	sub := args[0]
	fs := flag.NewFlagSet("fc-compose "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)

	cwd, _ := os.Getwd()
	def := fccompose.DefaultConfig(cwd)
	defSpot := fccompose.DefaultGravitonSpotStackConfig()

	kernelDir := fs.String("kernel-dir", def.KernelDir, "Directory containing Firecracker ARM64 Image / amd64 PVH ELF")
	buildDir := fs.String("build-dir", def.BuildDir, "Build/state output directory")
	rootfsPath := fs.String("rootfs", "", "Optional read-only .ext4 rootfs image staged onto local host disk (#19)")
	arch := fs.String("arch", string(def.Arch), "Target architecture: arm64 or amd64")
	vcpu := fs.Int64("vcpu", def.VCPU, "MicroVM vCPU count (1..16)")
	memMiB := fs.Int64("mem-mib", def.MemMiB, "MicroVM RAM in MiB (128..16384)")
	pgMode := fs.String("pg-mode", def.PostgresDataMode, "Postgres volume mode: persistent or ephemeral")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON")

	// v0.4 Scale-to-Zero AWS Graviton Spot GitHub Actions CI flags
	ciSlot := fs.Int64("slot", 1, "Isolated CI job bridge slot (1..64 -> fcbr<slot> 172.16.<slot>.0/24)")
	ciJobID := fs.Int64("job-id", 1001, "GitHub Actions workflow_job ID")
	ciRepo := fs.String("repo", "Imagine-27/fc-compose", "GitHub owner/repo for CI slot plan")
	ciInstance := fs.String("instance-type", defSpot.InstanceType, "Graviton bare-metal instance type (e.g. c8g.metal-24xl, c9g.metal-48xl)")
	ciMaxPrice := fs.Int64("max-price-cents", defSpot.MaxPriceCentsPerHr, "Spot price ceiling in USD cents/hour")
	ciMaxUptime := fs.Int64("max-uptime-mins", defSpot.MaxUptimeMins, "Hard dead-man shutdown timer in minutes")
	ciSpendCap := fs.Int64("spend-cap-cents", defSpot.SpendCapCents, "Maximum total USD cents per Spot host wake cycle")
	ciMinIdle := fs.Int64("min-idle-secs", defSpot.MinIdleSecs, "Idle seconds before scaling Graviton Spot host to zero (>=30)")
	ciMaxSlots := fs.Int64("max-slots", defSpot.MaxSlots, "Maximum concurrent CI job slots per Graviton host (1..64)")
	ciListen := fs.String("listen", "127.0.0.1:8787", "Listen address for fc-compose ci-daemon")
	ciSecret := fs.String("webhook-secret", os.Getenv("FC_CI_WEBHOOK_SECRET"), "GitHub webhook HMAC secret")
	ciToken := fs.String("github-token", os.Getenv("FC_CI_GITHUB_TOKEN"), "GitHub token for generate-jitconfig")
	ciLabels := fs.String("labels", strings.Join(defSpot.RunnerLabels, ","), "Comma-separated runner labels accepted by ci-daemon")
	ciFCBin := fs.String("fc-bin", "firecracker", "Path to firecracker VMM binary for ci-smoke / ci-fleet")
	ciKernelPath := fs.String("kernel-path", "", "Path to guest vmlinux kernel image for ci-smoke / ci-fleet")
	ciGoldenDir := fs.String("golden-dir", "", "Directory containing read-only golden .ext4 rootfs images")
	ciPollOnce := fs.Bool("poll-once", false, "Run a single outbound multi-repo queue poll cycle in ci-fleet")
	ciPollLoops := fs.Int("poll-loops", 0, "Run N outbound multi-repo queue poll cycles (with 3s sleep) in ci-fleet")
	ciMinSlot := fs.Int64("min-slot", 1, "Minimum CI slot index to allocate (1..64)")
	ciOnlyRepos := fs.String("only-repos", "", "Optional comma-separated owner/repo filter for ci-fleet")
	ciWorkspace := fs.String("workspace", "", "Host workspace directory to stage into ephemeral scratch ext4 for ci-exec")
	ciCmd := fs.String("cmd", "", "Shell command to execute inside ephemeral Alpine Firecracker microVM via virtio-vsock for ci-exec")
	ciExportDir := fs.String("export-dir", "", "Optional host directory to harvest /scratch/export from ephemeral ext4 before teardown")
	ciScratchMiB := fs.Int64("scratch-mib", 4096, "Ephemeral scratch ext4 disk size in MiB for ci-exec (>= 512)")
	ciSiblings := fs.String("siblings", "", "Sibling microVMs to boot beside the runner for ci-exec: name:port[:mem_mib[:id]],... (image <name>.ext4, id N at 172.16.<slot>.<10+N>, TCP readiness)")
	ciRunnerImage := fs.String("runner-image", "", "Golden rootfs base name for the ci-exec runner (<name>.ext4 in -golden-dir; default gh-runner)")
	ciJailerBin := fs.String("jailer-bin", "", "Path to Firecracker's jailer; when set, ci-exec and ci-smoke run every microVM in a chroot as -jail-uid with cgroup limits, and refuse the job if that is not in force")
	ciJailUID := fs.Int64("jail-uid", 0, "Unprivileged UID and GID for this slot's jailed microVMs (1000 or higher; give each slot its own)")
	ciActionsRunner := fs.String("actions-runner", "", "Base name of the GitHub Actions runner drive (<name>.ext4 in -golden-dir), mounted read-only at /run/actions-runner. Without -cmd, run one GitHub job whose single-use JIT config is read from standard input")
	ciDenyTCP := fs.String("deny-tcp", "", "Comma-separated TCP destination ports the ci-exec microVMs may not connect to outside their slot")
	ciTimeout := fs.Duration("timeout", 0, "Stop the ci-exec job and tear the slot down after this long, e.g. 6h (0 = no limit)")
	ciJobWait := fs.Duration("job-wait", 0, "With -actions-runner: stop when GitHub has given the runner no job after this long (0 = wait)")
	ciCacheDrive := fs.String("cache-drive", "", "Host block device or file attached read-write to the ci-exec runner as a dependency cache (guest: /run/cache)")
	ciLangDrive := fs.String("lang-drive", "", "Plain ext4 attached read-write as the language tool cache when -cache-drive is empty (guest: /run/cache)")

	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}

	cfg := def
	cfg.KernelDir = *kernelDir
	cfg.BuildDir = *buildDir
	cfg.RootfsPath = *rootfsPath
	cfg.Arch = fccompose.Arch(*arch)
	cfg.VCPU = *vcpu
	cfg.MemMiB = *memMiB
	cfg.PostgresDataMode = *pgMode
	cfg.VsockPath = filepath.Join(os.TempDir(), fmt.Sprintf("fc-compose-%s.vsock", cfg.Arch))

	orch := fccompose.NewOrchestrator(cfg)
	cluster := fccompose.NewClusterOrchestrator(cfg)
	var (
		res any
		err error
	)
	switch sub {
	case "init":
		var guide string
		guide, err = fccompose.InitWorkspace(cwd)
		if err == nil {
			res = map[string]string{"quickstart": guide, "status": "initialized"}
		}
	case "plan":
		specs := fccompose.DefaultTopology()
		err = fccompose.ValidateTopology(specs)
		if err == nil {
			if !*asJSON {
				fmt.Fprint(stdout, fccompose.FormatBootPlan(specs))
				return 0
			}
			res = specs
		}
	case "prepare":
		res, err = fccompose.PrepareManifest(cfg)
	case "up":
		res, err = orch.Up()
	case "down":
		res, err = orch.Down()
	case "status":
		res, err = orch.Status()
	case "logs":
		var logs string
		logs, err = orch.Logs()
		if err == nil {
			fmt.Fprint(stdout, logs)
			return 0
		}
	case "smoke":
		res, err = orch.Smoke(context.Background())
	case "cluster-up":
		res, err = cluster.ClusterUp(context.Background(), fccompose.DefaultTopology())
	case "cluster-down":
		res, err = cluster.ClusterDown()
	case "cluster-status":
		res, err = cluster.ClusterStatus()
	case "ci-plan":
		var plan fccompose.CISlotPlan
		plan, err = fccompose.BuildCISlotPlan(
			*ciSlot,
			*ciJobID,
			1,
			*ciRepo,
			splitCSV(*ciLabels),
			filepath.Join(*buildDir, "golden"),
			filepath.Join(*buildDir, "ci-work"),
			fccompose.CITopology(),
		)
		if err == nil {
			if !*asJSON {
				fmt.Fprint(stdout, fccompose.FormatCISlotPlan(plan))
				return 0
			}
			res = plan
		}
	case "ci-cfn":
		spotCfg := defSpot
		spotCfg.InstanceType = *ciInstance
		spotCfg.Arch = fccompose.Arch(*arch)
		spotCfg.MaxPriceCentsPerHr = *ciMaxPrice
		spotCfg.MaxUptimeMins = *ciMaxUptime
		spotCfg.SpendCapCents = *ciSpendCap
		spotCfg.MinIdleSecs = *ciMinIdle
		spotCfg.MaxSlots = *ciMaxSlots
		spotCfg.RunnerLabels = splitCSV(*ciLabels)
		var cfn []byte
		cfn, err = fccompose.EmitGravitonSpotCloudFormation(spotCfg)
		if err == nil {
			_, _ = stdout.Write(cfn)
			return 0
		}
	case "ci-cutover":
		res = fccompose.DefaultRepoLabelCutover()
	case "ci-fleet":
		fleet := fccompose.DefaultCodeRepoFleet()
		if !*ciPollOnce && *ciPollLoops <= 0 {
			res = map[string]any{
				"mode":               "zero-inbound-https-poller",
				"inbound_ports":      0,
				"linux_code_repos":   len(fleet),
				"max_concurrent_vms": *ciMaxSlots * 6,
				"fleet_repositories": fleet,
			}
			break
		}
		golden := *ciGoldenDir
		if golden == "" {
			golden = filepath.Join(*buildDir, "golden")
		}
		var backend fccompose.SlotLifecycleBackend
		if *ciKernelPath != "" {
			var kvmB *fccompose.KVMFirecrackerSlotBackend
			kvmB, err = fccompose.NewKVMFirecrackerSlotBackend(*ciFCBin, *ciKernelPath, *vcpu, *memMiB)
			if err == nil {
				kvmB.ReadyTimeout = 180 * time.Second
				backend = kvmB
			}
		}
		if err == nil {
			var poller *fccompose.MultiRepoFleetPoller
			poller, err = fccompose.NewMultiRepoFleetPoller(*ciToken, *ciMaxSlots, golden, filepath.Join(*buildDir, "ci-work"), nil, backend)
			if err == nil {
				poller.Allocator.SetMinSlot(*ciMinSlot)
				if *ciOnlyRepos != "" {
					allow := make(map[string]bool)
					for _, r := range splitCSV(*ciOnlyRepos) {
						allow[strings.ToLower(r)] = true
					}
					var filtered []fccompose.RepoLabelMapping
					for _, m := range poller.Repos {
						if allow[strings.ToLower(m.Repo)] {
							filtered = append(filtered, m)
						}
					}
					poller.Repos = filtered
				}
				loops := *ciPollLoops
				if loops <= 0 {
					loops = 1
				}
				var allBooted []fccompose.CISlotPlan
				for i := 0; i < loops; i++ {
					var b []fccompose.CISlotPlan
					b, err = poller.PollOnce(context.Background())
					allBooted = append(allBooted, b...)
					if err != nil || i+1 == loops {
						break
					}
					time.Sleep(3 * time.Second)
				}
				// If loops > 1 and jobs are still running in KVM slots, wait for slots to drain
				if err == nil && *ciPollLoops > 1 {
					for wait := 0; wait < 240; wait++ {
						active, starting, _ := poller.Allocator.Counts(time.Now())
						if active == 0 && starting == 0 {
							break
						}
						time.Sleep(2 * time.Second)
					}
				}
				res = allBooted
			}
		}
	case "ci-smoke":
		golden := *ciGoldenDir
		if golden == "" {
			golden = filepath.Join(*buildDir, "golden")
		}
		kpath := *ciKernelPath
		if kpath == "" {
			kpath = filepath.Join(*kernelDir, "vmlinux")
		}
		var kvmBackend *fccompose.KVMFirecrackerSlotBackend
		kvmBackend, err = fccompose.NewKVMFirecrackerSlotBackend(*ciFCBin, kpath, *vcpu, *memMiB)
		if err == nil {
			kvmBackend.Jail = fccompose.SlotJail{JailerBin: *ciJailerBin, UID: *ciJailUID}
			res, err = fccompose.RunCISmokeE2E(context.Background(), kvmBackend, *ciSlot, *ciJobID, *ciRepo, golden, *buildDir)
		}
	case "ci-exec":
		golden := *ciGoldenDir
		if golden == "" {
			golden = filepath.Join(*buildDir, "golden")
		}
		kpath := *ciKernelPath
		if kpath == "" {
			kpath = filepath.Join(*kernelDir, "vmlinux")
		}
		var kvmBackend *fccompose.KVMFirecrackerSlotBackend
		kvmBackend, err = fccompose.NewKVMFirecrackerSlotBackend(*ciFCBin, kpath, *vcpu, *memMiB)
		if err == nil {
			if *ciScratchMiB < 512 {
				err = fmt.Errorf("fccompose: invalid -scratch-mib %d (must be >= 512)", *ciScratchMiB)
			} else {
				kvmBackend.ReadyTimeout = 180 * time.Second
				kvmBackend.ExportDir = *ciExportDir
				kvmBackend.ScratchSizeMiB = *ciScratchMiB
				kvmBackend.CacheDrivePath = *ciCacheDrive
				kvmBackend.LangDrivePath = *ciLangDrive
				kvmBackend.Jail = fccompose.SlotJail{JailerBin: *ciJailerBin, UID: *ciJailUID}
				kvmBackend.JobWait = *ciJobWait
				kvmBackend.DenyTCPPorts, err = fccompose.ParsePorts(*ciDenyTCP)
				// A signal or the time limit ends the job and still tears the slot down.
				ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
				defer stop()
				if *ciTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, *ciTimeout)
					defer cancel()
				}
				var exitCode int
				if err != nil {
					// an invalid -deny-tcp is reported below
				} else if *ciSiblings == "" && *ciRunnerImage == "" && *ciActionsRunner == "" {
					res, exitCode, err = fccompose.RunCIExec(ctx, kvmBackend, *ciSlot, *ciJobID, *ciRepo, golden, *buildDir, *ciWorkspace, *ciCmd, stdout)
				} else {
					var sibs, specs []fccompose.ServiceSpec
					if sibs, err = fccompose.ParseSiblings(*ciSiblings); err == nil {
						specs, err = fccompose.NamedSiblingTopology(sibs, *ciRunnerImage)
					}
					var jit string
					if err == nil && *ciActionsRunner != "" {
						kvmBackend.RunnerDrivePath, jit, err = actionsJob(golden, *ciActionsRunner, *ciCmd, stdin)
					}
					if err == nil && *ciActionsRunner != "" && *ciCmd == "" {
						res, exitCode, err = fccompose.RunCIActionsJob(ctx, kvmBackend, *ciSlot, *ciJobID, *ciRepo, golden, *buildDir, jit, specs, stdout)
					} else if err == nil {
						res, exitCode, err = fccompose.RunCIExecTopology(ctx, kvmBackend, *ciSlot, *ciJobID, *ciRepo, golden, *buildDir, *ciWorkspace, *ciCmd, specs, stdout)
					}
				}
				if err == nil && !*asJSON {
					return exitCode
				}
				if err == nil && exitCode != 0 {
					err = fmt.Errorf("fccompose: guest command exited with code %d", exitCode)
				}
			}
		}
	case "ci-daemon":
		labelMap := make(map[string]bool)
		for _, l := range splitCSV(*ciLabels) {
			labelMap[l] = true
		}
		minter := fccompose.GitHubRESTJITMinter{Token: *ciToken}
		var daemon *fccompose.CIDaemon
		daemon, err = fccompose.NewCIDaemon(fccompose.CIDaemonConfig{
			WebhookSecret:  *ciSecret,
			AcceptedLabels: labelMap,
			MaxSlots:       *ciMaxSlots,
			MinIdleSecs:    *ciMinIdle,
			GoldenDir:      filepath.Join(*buildDir, "golden"),
			WorkDir:        filepath.Join(*buildDir, "ci-work"),
			Specs:          fccompose.CITopology(),
		}, minter, nil)
		if err == nil {
			srv := &http.Server{
				Addr:              *ciListen,
				Handler:           daemon.Handler(),
				ReadHeaderTimeout: 5 * time.Second,
			}
			err = srv.ListenAndServe()
		}
	default:
		fmt.Fprintf(stderr, "fc-compose: unknown subcommand %q\n", sub)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "fc-compose %s: %v\n", sub, err)
		return failureCode(err)
	}
	if !*asJSON {
		if st, ok := res.(fccompose.RuntimeState); ok {
			printRuntimeSummary(stdout, st)
			return 0
		}
		if cs, ok := res.(fccompose.ClusterState); ok {
			printClusterSummary(stdout, cs)
			return 0
		}
	}
	raw, _ := json.MarshalIndent(res, "", "  ")
	fmt.Fprintln(stdout, string(raw))
	return 0
}

// failureCode is the exit code for a command that failed: 124 when it ran out of its time limit,
// as a guest does that stops its own job at the limit, and 1 otherwise.
func failureCode(err error) int {
	if errors.Is(err, context.DeadlineExceeded) {
		return 124
	}
	return 1
}

// stdin is where ci-exec -actions-runner reads the JIT config: never from an argument or a file,
// which other processes on the host could read.
var stdin io.Reader = os.Stdin

// actionsJob resolves the runner drive and reads the JIT config for one GitHub Actions job.
func actionsJob(goldenDir, name, cmd string, in io.Reader) (drive, jitConfig string, err error) {
	if name != filepath.Base(name) {
		return "", "", fmt.Errorf("fccompose: invalid runner drive name %q", name)
	}
	drive = filepath.Join(goldenDir, name+".ext4")
	if _, err := os.Stat(drive); err != nil {
		return "", "", fmt.Errorf("fccompose: runner drive: %w", err)
	}
	if cmd != "" {
		return drive, "", nil // the drive is attached and the command runs instead of a job
	}
	raw, err := io.ReadAll(io.LimitReader(in, 1<<20))
	if err != nil {
		return "", "", fmt.Errorf("fccompose: read the JIT config: %w", err)
	}
	return drive, strings.TrimSpace(string(raw)), nil
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		t := strings.TrimSpace(p)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

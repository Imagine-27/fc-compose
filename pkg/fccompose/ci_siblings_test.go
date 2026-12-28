package fccompose

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseSiblingsAndNamedTopology(t *testing.T) {
	sibs, err := ParseSiblings(" postgres16:5432:256 , valkey8:6379 ,")
	if err != nil {
		t.Fatalf("ParseSiblings: %v", err)
	}
	if len(sibs) != 2 || sibs[0].ID != 0 || sibs[0].Name != "postgres16" || sibs[0].Port != 5432 || sibs[0].MemMiB != 256 ||
		sibs[1].ID != 1 || sibs[1].Name != "valkey8" || sibs[1].Port != 6379 || sibs[1].MemMiB != 0 || sibs[1].Image != "valkey8" {
		t.Fatalf("unexpected siblings: %+v", sibs)
	}
	if none, nerr := ParseSiblings(""); nerr != nil || len(none) != 0 {
		t.Fatalf("empty list must parse to nothing: %v %v", none, nerr)
	}
	for _, bad := range []string{
		"postgres16",      // no port
		"a:1:2:3",         // too many fields
		"Postgres:5432",   // upper case
		"gh-runner:5432",  // reserved name
		"../etc:5432",     // path characters
		"pg:5432,pg:5433", // name twice
		"pg:5432,vk:5432", // port twice
		"pg:80",           // port below 1024
		"pg:abc",          // port not a number
		"pg:5432:32",      // memory too small
		"pg:5432:99999",   // memory too large
		"pg:5432:x",       // memory not a number
		"a:2001,b:2002,c:2003,d:2004,e:2005,f:2006,g:2007,h:2008,i:2009", // nine siblings
	} {
		if _, perr := ParseSiblings(bad); perr == nil {
			t.Fatalf("ParseSiblings(%q) must fail", bad)
		}
	}

	// An explicit id fixes the address whichever siblings are asked for: valkey8 alone stays at .11.
	only, err := ParseSiblings("valkey8:6379:0:1")
	if err != nil || len(only) != 1 || only[0].ID != 1 || only[0].MemMiB != 0 || only[0].Layer != ServiceLayer(1) {
		t.Fatalf("explicit id: %+v %v", only, err)
	}
	for _, bad := range []string{"pg:5432:0:8", "pg:5432:0:-1", "pg:5432:0:x", "pg:5432:0:1,vk:6379:0:1", "pg:5432:0:1:9"} {
		if _, perr := ParseSiblings(bad); perr == nil {
			t.Fatalf("ParseSiblings(%q) must fail", bad)
		}
	}

	specs, err := NamedSiblingTopology(sibs, "toolchain-go")
	if err != nil {
		t.Fatalf("NamedSiblingTopology: %v", err)
	}
	if len(specs) != 3 || specs[2].ID != ServiceIDGHRunner || specs[2].Name != "gh-runner" || specs[2].Image != "toolchain-go" {
		t.Fatalf("unexpected topology: %+v", specs)
	}
	if def, derr := NamedSiblingTopology(nil, ""); derr != nil || len(def) != 1 || def[0].Image != "gh-runner" {
		t.Fatalf("default runner image: %+v %v", def, derr)
	}
	if _, ierr := NamedSiblingTopology(nil, "../x"); ierr == nil {
		t.Fatal("a runner image with path characters must be refused")
	}
	if _, merr := NamedSiblingTopology(make([]ServiceSpec, MaxNamedSiblings+1), ""); merr == nil {
		t.Fatal("more siblings than a slot holds must be refused")
	}
	if _, verr := NamedSiblingTopology([]ServiceSpec{{ID: 0, Name: "a", Port: 2001}, {ID: 1, Name: "b", Port: 2001}}, ""); verr == nil {
		t.Fatal("a port collision must be refused by topology validation")
	}
}

func TestNamedSiblingPlanConfigsAndExec(t *testing.T) {
	tmp := t.TempDir()
	golden := filepath.Join(tmp, "golden")
	work := filepath.Join(tmp, "work")
	if err := os.MkdirAll(golden, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, img := range []string{"postgres16", "valkey8", "toolchain-go"} {
		if err := os.WriteFile(filepath.Join(golden, img+".ext4"), []byte("ext4"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sibs, _ := ParseSiblings("postgres16:5432:256,valkey8:6379")
	specs, _ := NamedSiblingTopology(sibs, "toolchain-go")

	plan, err := BuildCISlotPlan(4, 77001, 1, "Imagine-27/fc-cloud", []string{"self-hosted"}, golden, work, specs)
	if err != nil {
		t.Fatalf("BuildCISlotPlan: %v", err)
	}
	byName := map[string]CISlotNode{}
	for i, n := range plan.Nodes {
		if n.IsRunner {
			plan.Nodes[i].CacheDrivePath = "/dev/mapper/fc-cache-4"
		}
		byName[n.Name] = plan.Nodes[i]
	}
	pg, vk, rn := byName["postgres16"], byName["valkey8"], byName["gh-runner"]
	if pg.GuestIP != "172.16.4.10" || vk.GuestIP != "172.16.4.11" || pg.HealthScheme != "tcp" || vk.HealthScheme != "tcp" {
		t.Fatalf("sibling addresses or readiness scheme wrong: pg=%+v vk=%+v", pg, vk)
	}
	if pg.GuestCID != SlotGuestCid(4, 0) || vk.GuestCID != SlotGuestCid(4, 1) || rn.GuestCID != SlotGuestCid(4, ServiceIDGHRunner) {
		t.Fatalf("guest CIDs wrong: pg=%d vk=%d runner=%d", pg.GuestCID, vk.GuestCID, rn.GuestCID)
	}
	if filepath.Base(rn.GoldenRootfsPath) != "toolchain-go.ext4" || filepath.Base(pg.GoldenRootfsPath) != "postgres16.ext4" {
		t.Fatalf("golden image paths wrong: runner=%s pg=%s", rn.GoldenRootfsPath, pg.GoldenRootfsPath)
	}
	if got := siblingAddrs(plan); got != "postgres16@172.16.4.10:5432,valkey8@172.16.4.11:6379" {
		t.Fatalf("siblingAddrs = %q", got)
	}

	if err := os.MkdirAll(filepath.Dir(rn.VMConfigPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteSlotVMConfigs(plan, "/tmp/vmlinux", 2, 2048); err != nil {
		t.Fatalf("WriteSlotVMConfigs: %v", err)
	}
	read := func(n CISlotNode) string {
		raw, rerr := os.ReadFile(n.VMConfigPath)
		if rerr != nil {
			t.Fatal(rerr)
		}
		return string(raw)
	}
	runnerCfg := read(rn)
	for _, want := range []string{"fc.svc=postgres16@172.16.4.10:5432,valkey8@172.16.4.11:6379", "fc.siblings=2", `"drive_id": "cache"`, "/dev/mapper/fc-cache-4", `"mem_size_mib": 2048`} {
		if !strings.Contains(runnerCfg, want) {
			t.Fatalf("runner VM config is missing %q:\n%s", want, runnerCfg)
		}
	}
	pgCfg, vkCfg := read(pg), read(vk)
	// A named sibling boots with the kernel's own log quieted; the runner keeps its full log.
	if !strings.Contains(pgCfg, `"boot_args": "quiet console=`) || !strings.Contains(vkCfg, `"boot_args": "quiet console=`) || strings.Contains(runnerCfg, "quiet") {
		t.Fatalf("quiet boot is for named siblings only:\n%s\n%s", pgCfg, runnerCfg)
	}
	if !strings.Contains(pgCfg, `"mem_size_mib": 256`) || strings.Contains(pgCfg, "fc.svc=") || strings.Contains(pgCfg, `"cache"`) {
		t.Fatalf("postgres16 VM config wrong:\n%s", pgCfg)
	}
	if !strings.Contains(vkCfg, `"mem_size_mib": 128`) || !strings.Contains(vkCfg, "fc.service=valkey8") || !strings.Contains(vkCfg, "fc.port=6379") {
		t.Fatalf("valkey8 VM config wrong:\n%s", vkCfg)
	}

	// Readiness timing is read from each sibling's console log; a log for another service or
	// without the line reports nothing.
	_ = os.WriteFile(nodeLogPath(pg), []byte("boot...\nFC_SERVICE_READY service=postgres16 engine=image addr=0.0.0.0:5432 uptime_ms=312\n"), 0o644)
	_ = os.WriteFile(nodeLogPath(vk), []byte("FC_SERVICE_READY service=other engine=image addr=0.0.0.0:6379 uptime_ms=5\n"), 0o644)
	got := SiblingReadyMillis(plan)
	if len(got) != 1 || got["postgres16"].UptimeMS != 312 || got["postgres16"].InitMS != -1 || got["postgres16"].ServiceStartMS() != -1 {
		t.Fatalf("SiblingReadyMillis = %v", got)
	}
	// With init_ms the service's own start time is separated from kernel boot.
	_ = os.WriteFile(nodeLogPath(pg), []byte("FC_SERVICE_READY service=postgres16 engine=image addr=0.0.0.0:5432 uptime_ms=312 init_ms=130\n"), 0o644)
	if tm := SiblingReadyMillis(plan)["postgres16"]; tm.InitMS != 130 || tm.ServiceStartMS() != 182 {
		t.Fatalf("service start time = %+v", tm)
	}
	if (SiblingTiming{UptimeMS: 5, InitMS: 9}).ServiceStartMS() != -1 {
		t.Fatal("an init time after the ready time is not a measurement")
	}

	kvm, err := NewKVMFirecrackerSlotBackend("/usr/local/bin/firecracker", "/tmp/vmlinux", 1, 128)
	if err != nil {
		t.Fatal(err)
	}
	kvm.Runner = &fakeHostCmdRunner{}
	kvm.Prober = alwaysHealthyProber{}
	kvm.ReadyTimeout = 2 * time.Second
	kvm.PollInterval = 10 * time.Millisecond
	kvm.ScratchSizeMiB = 1
	kvm.CacheDrivePath = " /dev/mapper/fc-cache-4 "
	var out bytes.Buffer
	rep, code, err := RunCIExecTopology(context.Background(), kvm, 4, 77002, "Imagine-27/fc-cloud", golden, filepath.Join(tmp, "work2"), "", "echo ok", specs, &out)
	if err != nil || code != 0 || rep.MicroVMCount != 3 || !rep.TornDown {
		t.Fatalf("RunCIExecTopology: code=%d err=%v rep=%+v out=%s", code, err, rep, out.String())
	}
	if _, code, err := RunCIExecTopology(context.Background(), kvm, 4, 77003, "Imagine-27/fc-cloud", golden, work, "", " ", specs, nil); err == nil || code != 2 {
		t.Fatalf("an empty command must be refused with code 2, got code=%d err=%v", code, err)
	}
}

// jobGuest is the fake host runner plus a guest that ends an Actions job with result.
type jobGuest struct {
	fakeHostCmdRunner
	t      *testing.T
	result string
}

func (g *jobGuest) StartDaemon(ctx context.Context, logPath, name string, args ...string) (int, func() error, error) {
	pid, stop, err := g.fakeHostCmdRunner.StartDaemon(ctx, logPath, name, args...)
	if strings.Contains(logPath, "gh-runner.log") && g.result != "" {
		f, ferr := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if ferr != nil {
			g.t.Fatal(ferr)
		}
		_, _ = f.WriteString(g.result)
		_ = f.Close()
	}
	return pid, stop, err
}

func TestRunCIActionsJob(t *testing.T) {
	// A vsock path must fit in sun_path, which a macOS test directory does not always leave room for.
	tmp, err := os.MkdirTemp("/tmp", "fcj")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	golden, work := filepath.Join(tmp, "g"), filepath.Join(tmp, "w")
	_ = os.MkdirAll(golden, 0o755)
	_ = os.WriteFile(filepath.Join(golden, "tc-go.ext4"), []byte("ext4"), 0o644)
	specs, err := NamedSiblingTopology(nil, "tc-go")
	if err != nil {
		t.Fatal(err)
	}
	const token = "SINGLE-USE-JIT-CONFIG"
	backend := func(result string) (*KVMFirecrackerSlotBackend, *jobGuest) {
		b, err := NewKVMFirecrackerSlotBackend("firecracker", "/tmp/vmlinux", 16, 16384)
		if err != nil {
			t.Fatal(err)
		}
		g := &jobGuest{t: t, result: result}
		b.Runner, b.Prober = g, alwaysHealthyProber{}
		b.ReadyTimeout, b.PollInterval, b.ScratchSizeMiB = 2*time.Second, 5*time.Millisecond, 1
		b.RunnerDrivePath = filepath.Join(golden, "actions-runner.ext4")
		b.DenyTCPPorts = []int{25, 3333}
		return b, g
	}
	for result, want := range map[string]int{
		"\nFC_EXEC_EXIT code=0\n":   0,
		"\nFC_EXEC_EXIT code=1\n":   1,
		"\nFC_EXEC_EXIT code=130\n": 130,
		"\nFC_EXEC_EXIT c[    1.224791] reboot: Restarting system\node=0\n[    1.225505] reboot: machine restart\nFirecracker exiting successfully. exit_code=0\n": 0, // as seen
		"\nFC_EXEC_EXIT code=1[    1.224791] reboot: Restarting system\r\n\r\n":                                                                                    1,
		"\nFC_EXEC_EXIT code=1[    1.224791] a\r\n[    1.224799] b\r\n3[    1.224800] c\r\n0\r\n":                                                                  130,
		"\nFC_EXEC_EXIT c[    1.224791] reboot: Restarting system\nFirecracker exiting successfully.\n":                                                            125, // the rest was lost
		"Firecracker exiting successfully. exit_code=0\n":                                                                                                          125, // the guest vanished without a result
	} {
		b, g := backend(result)
		var out bytes.Buffer
		rep, code, err := RunCIActionsJob(context.Background(), b, 5, 9, "o/r", golden, work, token+"\n", specs, &out)
		if err != nil || code != want || !rep.TornDown {
			t.Fatalf("%q: code=%d err=%v rep=%+v", result, code, err, rep)
		}
		cmds := strings.Join(g.cmds, "\n")
		if strings.Contains(cmds+out.String(), token) {
			t.Fatal("the JIT config reached a host command line or the job's output")
		}
		if !strings.Contains(cmds, "-I FORWARD -i fcbr5 ! -o fcbr5 -p tcp -m multiport --dports 25,3333 -j DROP") {
			t.Fatalf("denied ports are not blocked:\n%s", cmds)
		}
	}

	// A job that never ends is stopped by its context, and the slot is torn down.
	b, _ := backend("")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, code, err := RunCIActionsJob(ctx, b, 5, 10, "o/r", golden, work, token, specs, nil); code != 124 || err == nil {
		t.Fatalf("timeout: code=%d err=%v", code, err)
	}
	// So is a runner that GitHub gives no job, but not one that is working on a job.
	for result, want := range map[string]string{"Listening for Jobs\n": "no job within", "Running job: build\n": "deadline exceeded"} {
		b, _ := backend(result)
		b.JobWait = 100 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		_, code, err := RunCIActionsJob(ctx, b, 5, 12, "o/r", golden, work, token, specs, nil)
		cancel()
		if code != 124 || err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: code=%d err=%v", result, code, err)
		}
	}
	// And one that floods its console, without a line break to end it.
	b, _ = backend(strings.Repeat("x", 100<<10))
	b.MaxConsoleBytes = 64 << 10
	if _, code, err := RunCIActionsJob(context.Background(), b, 5, 13, "o/r", golden, work, token, specs, nil); code != 124 || err == nil || !strings.Contains(err.Error(), "console") {
		t.Fatalf("console flood: code=%d err=%v", code, err)
	}
	// And one whose microVM the host has ended: it is not waited for without end (#22).
	// The kernel's record is a folder here: the VMM is in it when the slot starts, and is taken out.
	b, _ = backend("Running job: build\n")
	b.Jail.procRoot = t.TempDir()
	for _, dir := range []string{"self", "4242"} {
		if err := os.Mkdir(filepath.Join(b.Jail.procRoot, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(b.Jail.procRoot, "4242", "stat"), []byte("4242 (firecracker) S 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.RemoveAll(filepath.Join(b.Jail.procRoot, "4242"))
	}()
	if _, code, err := RunCIActionsJob(context.Background(), b, 5, 14, "o/r", golden, work, token, specs, nil); code != 125 || err == nil || !strings.Contains(err.Error(), "gone without a result") {
		t.Fatalf("microVM gone: code=%d err=%v", code, err)
	}
	if _, code, err := RunCIActionsJob(context.Background(), b, 5, 11, "o/r", golden, work, " ", specs, nil); code != 2 || err == nil {
		t.Fatalf("no JIT config: code=%d err=%v", code, err)
	}

	// The runner drive is read-only and last, and the guest is told which device it is.
	for cache, dev := range map[string]string{"": "vdc", "/dev/mapper/c": "vdd"} {
		plan, err := BuildCISlotPlan(5, 12, 1, "o/r", nil, golden, work, specs)
		if err != nil {
			t.Fatal(err)
		}
		plan.Nodes[0].CacheDrivePath, plan.Nodes[0].RunnerDrivePath = cache, "/g/actions-runner.ext4"
		if err := WriteSlotVMConfigs(plan, "/k", 1, 512); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(plan.Nodes[0].VMConfigPath)
		var cfg FirecrackerSlotVMConfig
		_ = json.Unmarshal(raw, &cfg)
		last := cfg.Drives[len(cfg.Drives)-1]
		if last.DriveID != "runner" || !last.IsReadOnly || !strings.HasSuffix(cfg.BootSource.BootArgs, " fc.runner="+dev) {
			t.Fatalf("cache=%q: %+v args=%s", cache, last, cfg.BootSource.BootArgs)
		}
	}
}

func TestDeniedPorts(t *testing.T) {
	ports, err := ParsePorts(" 25, 3333 ,,65535")
	if err != nil || len(ports) != 3 || ports[2] != 65535 {
		t.Fatalf("ParsePorts = %v %v", ports, err)
	}
	for _, bad := range []string{"0", "65536", "x", "25;rm"} {
		if _, err := ParsePorts(bad); err == nil {
			t.Errorf("ParsePorts(%q) must fail", bad)
		}
	}
	var many []int
	for p := 1; p <= 16; p++ {
		many = append(many, p)
	}
	rules := slotFirewall(CISlotPlan{BridgeName: "fcbr1", SubnetCIDR: "172.16.1.0/24"}, SlotJail{}, many...)
	var got []string
	for _, r := range rules {
		if a := strings.Join(r.args(r.op), " "); strings.Contains(a, "multiport") {
			if !r.blocks() {
				t.Errorf("%q does not count as a blocking rule", a)
			}
			got = append(got, a)
		}
	}
	if len(got) != 2 || !strings.HasSuffix(got[1], "--dports 16 -j DROP") {
		t.Fatalf("16 ports must be split over two rules: %v", got)
	}
}

func TestZeroSpinSiblingProfilesValidationAndScripts(t *testing.T) {
	// 1. DefaultSiblingProfile assigns strict zero-spin idle modes
	if p := DefaultSiblingProfile("chain-node"); p.IdleMode != IdleModeOnTxAutomine || !p.ZeroPeriodicTimers || !p.QuietKernelLog {
		t.Fatalf("unexpected chain-node profile: %+v", p)
	}
	if p := DefaultSiblingProfile("anvil-main"); p.IdleMode != IdleModeOnTxAutomine || p.DefaultPort != 8545 {
		t.Fatalf("unexpected anvil profile: %+v", p)
	}
	if p := DefaultSiblingProfile("sqs-local"); p.IdleMode != IdleModeWakeableLongPoll || p.LongPollWaitSecs != 20 || p.MinPollFloorMillis < 50 {
		t.Fatalf("unexpected sqs profile: %+v", p)
	}
	if p := DefaultSiblingProfile("migrate"); p.IdleMode != IdleModeOneShotHalt {
		t.Fatalf("unexpected migrate profile: %+v", p)
	}
	if p := DefaultSiblingProfile("postgres16"); p.IdleMode != IdleModeEventDriven || p.DefaultPort != 55432 {
		t.Fatalf("unexpected postgres16 profile: %+v", p)
	}
	if p := DefaultSiblingProfile("valkey8"); p.IdleMode != IdleModeEventDriven || p.DefaultPort != 6379 {
		t.Fatalf("unexpected valkey8 profile: %+v", p)
	}

	// 2. ValidateZeroSpinSiblingArgs blocks periodic block-mining flags and sub-50ms polling loops
	if err := ValidateZeroSpinSiblingArgs("chain-node", []string{"--host", "0.0.0.0", "--silent"}, 0); err != nil {
		t.Fatalf("on-tx automining args should pass: %v", err)
	}
	if err := ValidateZeroSpinSiblingArgs("geth-dev", []string{"--dev", "--dev.period", "0"}, 0); err != nil {
		t.Fatalf("geth --dev.period 0 (on-tx only) should pass: %v", err)
	}
	if err := ValidateZeroSpinSiblingArgs("geth-dev", []string{"--dev", "--dev.period=0"}, 250*time.Millisecond); err != nil {
		t.Fatalf("geth --dev.period=0 with 250ms floor should pass: %v", err)
	}
	for _, badArgs := range [][]string{
		{"--block-time", "1"},
		{"--block-time=2"},
		{"-b", "1"},
		{"--blockTime=1"},
		{"--dev.period", "1"},
		{"--dev.period=2"},
	} {
		if err := ValidateZeroSpinSiblingArgs("chain-node", badArgs, 0); err == nil {
			t.Fatalf("expected chain-node periodic mining args %v to be rejected", badArgs)
		}
	}
	if err := ValidateZeroSpinSiblingArgs("sqs", []string{"--busy-poll"}, 250*time.Millisecond); err == nil {
		t.Fatal("expected --busy-poll on queue sibling to be rejected")
	}
	if err := ValidateZeroSpinSiblingArgs("sqs", nil, 10*time.Millisecond); err == nil {
		t.Fatal("expected 10ms (< 50ms floor) idle poll interval to be rejected")
	}

	// 3. RenderZeroSpinServiceScript emits zero-spin /etc/fc-service/start launchers
	chainScript, err := RenderZeroSpinServiceScript("anvil", 0)
	if err != nil || !strings.Contains(chainScript, "FC_IDLE_MODE=on-tx-automine") || strings.Contains(chainScript, "--block-time") {
		t.Fatalf("unexpected anvil zero-spin script: err=%v\n%s", err, chainScript)
	}
	queueScript, err := RenderZeroSpinServiceScript("sqs", 9324)
	if err != nil || !strings.Contains(queueScript, "--wait-time-seconds 20") || !strings.Contains(queueScript, "--min-poll-ms 250") {
		t.Fatalf("unexpected sqs zero-spin script: err=%v\n%s", err, queueScript)
	}
	pgScript, err := RenderZeroSpinServiceScript("postgres16", 5432)
	if err != nil || !strings.Contains(pgScript, "autovacuum=off") || !strings.Contains(pgScript, "bgwriter_delay=10000ms") {
		t.Fatalf("unexpected postgres16 zero-spin script: err=%v\n%s", err, pgScript)
	}
	vkScript, err := RenderZeroSpinServiceScript("valkey8", 6379)
	if err != nil || !strings.Contains(vkScript, "--hz 1") {
		t.Fatalf("unexpected valkey8 zero-spin script: err=%v\n%s", err, vkScript)
	}
	customScript, err := RenderZeroSpinServiceScript("notary", 8090)
	if err != nil || !strings.Contains(customScript, "/usr/local/bin/notary") {
		t.Fatalf("unexpected custom zero-spin script: err=%v\n%s", err, customScript)
	}
	for _, badName := range []string{"gh-runner", "../bad", "BadUpper"} {
		if _, err := RenderZeroSpinServiceScript(badName, 8080); err == nil {
			t.Fatalf("expected invalid sibling name %q to fail", badName)
		}
	}
	if _, err := RenderZeroSpinServiceScript("notary", 80); err == nil {
		t.Fatal("expected privileged port 80 to fail RenderZeroSpinServiceScript")
	}

	// 4. Built-in CITopology enforces quiet kernel logs + fc.idle=... on every non-runner sibling
	tmp := t.TempDir()
	plan, err := BuildCISlotPlan(1, 88001, 1, "Imagine-27/ledger", []string{"self-hosted"}, filepath.Join(tmp, "g"), filepath.Join(tmp, "w"), CITopology())
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteSlotVMConfigs(plan, "/vmlinux", 2, 1024); err != nil {
		t.Fatal(err)
	}
	for _, n := range plan.Nodes {
		raw, rerr := os.ReadFile(n.VMConfigPath)
		if rerr != nil {
			t.Fatal(rerr)
		}
		var cfg FirecrackerSlotVMConfig
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		if n.IsRunner {
			if strings.Contains(cfg.BootSource.BootArgs, "quiet ") {
				t.Fatalf("runner must keep full kernel log: %s", cfg.BootSource.BootArgs)
			}
			continue
		}
		if !strings.HasPrefix(cfg.BootSource.BootArgs, "quiet ") || !strings.Contains(cfg.BootSource.BootArgs, "fc.idle=") {
			t.Fatalf("sibling %s missing quiet or fc.idle boot args: %s", n.Name, cfg.BootSource.BootArgs)
		}
		if n.Name == "chain-node" && !strings.Contains(cfg.BootSource.BootArgs, "fc.idle=on-tx-automine") {
			t.Fatalf("chain-node must enforce fc.idle=on-tx-automine: %s", cfg.BootSource.BootArgs)
		}
	}
}

func TestProcessGone(t *testing.T) {
	proc := t.TempDir()
	if processGone(proc, 7) {
		t.Fatal("a host without a process table says a process is gone")
	}
	for name, stat := range map[string]string{"7": "7 (fire cracker) S 1 7", "8": "8 (firecracker) Z 1 8", "9": "9 (x"} {
		if err := os.MkdirAll(filepath.Join(proc, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, name, "stat"), []byte(stat), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(proc, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	for pid, want := range map[int]bool{7: false, 8: true, 9: false, 10: true} {
		if got := processGone(proc, pid); got != want {
			t.Errorf("process %d gone = %v, want %v", pid, got, want)
		}
	}
	if err := os.Mkdir(filepath.Join(proc, "11"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(proc, "11", "stat"), 0o755); err != nil {
		t.Fatal(err)
	}
	if processGone(proc, 11) {
		t.Error("a record that cannot be read counts as gone")
	}
}

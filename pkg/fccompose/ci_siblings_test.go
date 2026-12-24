package fccompose

import (
	"bytes"
	"context"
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

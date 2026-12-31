package fccompose

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func signWebhookBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type fakeSlotBackend struct {
	booted   []CISlotPlan
	payloads []JITRunnerPayload
	tornDown []CISlotPlan
	bootErr  error
}

func (f *fakeSlotBackend) BootSlot(_ context.Context, plan CISlotPlan, payload JITRunnerPayload) error {
	if f.bootErr != nil {
		return f.bootErr
	}
	f.booted = append(f.booted, plan)
	f.payloads = append(f.payloads, payload)
	return nil
}

func (f *fakeSlotBackend) TeardownSlot(_ context.Context, plan CISlotPlan) error {
	f.tornDown = append(f.tornDown, plan)
	return nil
}

func TestFormalCICapSlotAndDrainPredicates(t *testing.T) {
	// SpendWithinCap (#4, #5): $3.00/hr * 60 mins <= $3.00 cap
	if !SpendWithinCap(300, 60, 300) {
		t.Fatal("expected 300c/hr * 60m <= 300c cap")
	}
	if SpendWithinCap(301, 60, 300) {
		t.Fatal("expected 301c/hr * 60m > 300c cap to fail")
	}
	if SpendWithinCap(0, 60, 300) || SpendWithinCap(300, 0, 300) || SpendWithinCap(300, 60, 0) {
		t.Fatal("expected non-positive bounds to fail SpendWithinCap")
	}

	// IdleDrainSafe (#4, #5)
	if !IdleDrainSafe(0, 0, 300, 300) {
		t.Fatal("expected idle host at 300s to be safe to drain")
	}
	if IdleDrainSafe(1, 0, 999, 300) || IdleDrainSafe(0, 1, 999, 300) {
		t.Fatal("must NEVER drain while any slot is active or starting")
	}
	if IdleDrainSafe(0, 0, 20, 20) {
		t.Fatal("min_idle_secs < 30 must be refused")
	}

	// JitDeliverySafe (#2, #5)
	if !JitDeliverySafe(true, true, true, false) {
		t.Fatal("expected verified ephemeral vsock-only JIT delivery to pass")
	}
	if JitDeliverySafe(false, true, true, false) || JitDeliverySafe(true, false, true, false) ||
		JitDeliverySafe(true, true, false, false) || JitDeliverySafe(true, true, true, true) {
		t.Fatal("expected weakened JIT delivery flags to be refused")
	}

	// GravitonMetalValid (#4, #5)
	if !GravitonMetalValid(0, true, true, 0) {
		t.Fatal("expected arm64 .metal terminate-on-shutdown 0-inbound host to pass")
	}
	if GravitonMetalValid(1, true, true, 0) || GravitonMetalValid(0, false, true, 0) ||
		GravitonMetalValid(0, true, false, 0) || GravitonMetalValid(0, true, true, 22) {
		t.Fatal("expected non-arm64, non-metal, non-terminating, or inbound-port host to fail")
	}

	// SlotSubnetDisjoint & SlotGuestCid global injectivity across all 64 slots x 12 services (#1, #5)
	seenCIDs := make(map[int64]bool)
	for s := int64(1); s <= MaxCISlots; s++ {
		if !SlotValid(s) {
			t.Fatalf("slot %d should be valid", s)
		}
		if s > 1 && !SlotSubnetDisjoint(1, s) {
			t.Fatalf("slots 1 and %d must have disjoint /24 subnets", s)
		}
		for svc := int64(0); svc <= ServiceIDGHRunner; svc++ {
			cid := SlotGuestCid(s, svc)
			if cid < 116 || seenCIDs[cid] {
				t.Fatalf("duplicate or low CID %d at slot=%d svc=%d", cid, s, svc)
			}
			seenCIDs[cid] = true
		}
	}
	if SlotValid(0) || SlotValid(65) || SlotSubnetOctet(0) != -1 || SlotGuestCid(0, 0) != -1 {
		t.Fatal("out-of-range slot bounds must fail closed")
	}
}

func TestLangDriveTakesTheThirdSlot(t *testing.T) {
	tmp := t.TempDir()
	plan, err := BuildCISlotPlan(3, 42, 7, "Imagine-27/fc-compose", []string{"self-hosted"}, filepath.Join(tmp, "golden"), filepath.Join(tmp, "work"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var runner *CISlotNode
	for i := range plan.Nodes {
		if plan.Nodes[i].IsRunner {
			runner = &plan.Nodes[i]
		}
	}
	if runner == nil {
		t.Fatal("plan has no runner")
	}
	runner.LangDrivePath = filepath.Join(tmp, "lang.ext4")
	if err := WriteSlotVMConfigs(plan, "/vmlinux", 2, 1024); err != nil {
		t.Fatal(err)
	}
	read := func() FirecrackerSlotVMConfig {
		t.Helper()
		raw, err := os.ReadFile(runner.VMConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		var cfg FirecrackerSlotVMConfig
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := read()
	if len(cfg.Drives) != 3 || cfg.Drives[2].DriveID != "lang" || cfg.Drives[2].PathOnHost != runner.LangDrivePath || cfg.Drives[2].IsReadOnly {
		t.Fatalf("language disk must be the third drive: %+v", cfg.Drives)
	}
	runner.CacheDrivePath = filepath.Join(tmp, "cache.img")
	if err := WriteSlotVMConfigs(plan, "/vmlinux", 2, 1024); err != nil {
		t.Fatal(err)
	}
	cfg = read()
	if len(cfg.Drives) != 3 || cfg.Drives[2].DriveID != "cache" || cfg.Drives[2].PathOnHost != runner.CacheDrivePath {
		t.Fatalf("the other cache drive keeps the third slot: %+v", cfg.Drives)
	}
}

func TestCISlotPlanVMConfigsAndAllocator(t *testing.T) {
	tmp := t.TempDir()
	golden := filepath.Join(tmp, "golden")
	work := filepath.Join(tmp, "work")

	plan, err := BuildCISlotPlan(3, 98765, 555, "Imagine-27/fc-compose", []string{"self-hosted", "compiler-ci"}, golden, work, nil)
	if err != nil {
		t.Fatalf("BuildCISlotPlan: %v", err)
	}
	if plan.BridgeName != "fcbr3" || plan.SubnetCIDR != "172.16.3.0/24" || plan.BridgeGatewayCIDR != "172.16.3.1/24" {
		t.Fatalf("unexpected bridge/subnet: %+v", plan)
	}
	txt := FormatCISlotPlan(plan)
	if !strings.Contains(txt, "fcbr3") || !strings.Contains(txt, "gh-runner") || !strings.Contains(txt, "jit-runner") {
		t.Fatalf("FormatCISlotPlan missing expected rows:\n%s", txt)
	}

	if err := WriteSlotVMConfigs(plan, "/var/lib/fc-compose/golden/vmlinux", 2, 1024); err != nil {
		t.Fatalf("WriteSlotVMConfigs: %v", err)
	}
	for _, n := range plan.Nodes {
		if len(n.TAPDevice) > 15 {
			t.Fatalf("TAP device %q exceeds Linux 15-char IFNAMSIZ limit", n.TAPDevice)
		}
		raw, err := os.ReadFile(n.VMConfigPath)
		if err != nil {
			t.Fatalf("missing VM config %s: %v", n.VMConfigPath, err)
		}
		var cfg FirecrackerSlotVMConfig
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("invalid VM JSON: %v", err)
		}
		if len(cfg.Drives) != 2 || !cfg.Drives[0].IsReadOnly || cfg.Drives[1].IsReadOnly {
			t.Fatalf("expected ro golden rootfs + rw ephemeral scratch drive: %+v", cfg.Drives)
		}
	}
	if err := WipeSlotEphemeralArtifacts(plan); err != nil {
		t.Fatalf("WipeSlotEphemeralArtifacts: %v", err)
	}
	if _, err := os.Stat(plan.Nodes[0].VMConfigPath); !os.IsNotExist(err) {
		t.Fatal("expected ephemeral slot artifacts to be wiped")
	}

	// Error cases
	if _, err := BuildCISlotPlan(0, 1, 1, "a/b", nil, golden, work, nil); err == nil {
		t.Fatal("expected slot 0 to fail")
	}
	if _, err := BuildCISlotPlan(1, 1, 1, "a/b", nil, golden, work, DefaultTopology()); err == nil {
		t.Fatal("expected topology without gh-runner to fail")
	}
	if err := WriteSlotVMConfigs(plan, "/vmlinux", 0, 512); err == nil {
		t.Fatal("expected invalid vcpu=0 to fail WriteSlotVMConfigs")
	}

	// SlotAllocator lifecycle & exhaustion
	if _, err := NewSlotAllocator(0); err == nil {
		t.Fatal("expected maxSlots=0 to fail")
	}
	alloc, err := NewSlotAllocator(2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alloc.Acquire(0, "a/b", time.Now()); err == nil {
		t.Fatal("expected jobID=0 to fail")
	}
	t0 := time.Date(2026, 12, 21, 17, 0, 0, 0, time.UTC)
	s1, err := alloc.Acquire(101, "Imagine-27/compiler", t0)
	if err != nil || s1 != 1 {
		t.Fatalf("expected slot 1, got %d err=%v", s1, err)
	}
	// Idempotent re-acquire for same jobID
	if s1Again, err := alloc.Acquire(101, "Imagine-27/compiler", t0); err != nil || s1Again != 1 {
		t.Fatalf("expected idempotent slot 1, got %d err=%v", s1Again, err)
	}
	s2, err := alloc.Acquire(102, "Imagine-27/fc-cloud", t0)
	if err != nil || s2 != 2 {
		t.Fatalf("expected slot 2, got %d err=%v", s2, err)
	}
	if _, err := alloc.Acquire(103, "Imagine-27/storage", t0); err == nil {
		t.Fatal("expected third concurrent job on 2-slot allocator to return busy error")
	}
	if err := alloc.MarkRunning(s1); err != nil {
		t.Fatalf("MarkRunning(1): %v", err)
	}
	if err := alloc.MarkRunning(99); err == nil {
		t.Fatal("expected unleased slot MarkRunning to fail")
	}
	runN, startN, idleS := alloc.Counts(t0.Add(10 * time.Minute))
	if runN != 1 || startN != 1 || idleS != 0 {
		t.Fatalf("unexpected counts while busy: run=%d start=%d idle=%d", runN, startN, idleS)
	}
	alloc.Release(101, t0.Add(1*time.Minute))
	alloc.Release(102, t0.Add(2*time.Minute))
	if _, ok := alloc.Release(999, t0); ok {
		t.Fatal("expected unknown job release to return false")
	}
	runN, startN, idleS = alloc.Counts(t0.Add(7 * time.Minute))
	if runN != 0 || startN != 0 || idleS != 300 {
		t.Fatalf("expected 300s idle after full drain, got run=%d start=%d idle=%d", runN, startN, idleS)
	}
}

func TestCIDaemonWebhookJITMinterAndUnixVsock(t *testing.T) {
	// 1. Mock GitHub generate-jitconfig API
	ghAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/actions/runners/generate-jitconfig") {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer ghs_test_token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"encoded_jit_config":"JIT_BASE64_EPHEMERAL_PAYLOAD"}`))
	}))
	defer ghAPI.Close()

	minter := GitHubRESTJITMinter{
		BaseURL: ghAPI.URL,
		Token:   "ghs_test_token",
		Client:  ghAPI.Client(),
	}
	backend := &fakeSlotBackend{}
	tmp := t.TempDir()
	now := time.Date(2026, 12, 21, 17, 0, 0, 0, time.UTC)

	if _, err := NewCIDaemon(CIDaemonConfig{}, minter, backend); err == nil {
		t.Fatal("expected missing webhook secret to fail")
	}
	if _, err := NewCIDaemon(CIDaemonConfig{WebhookSecret: "sec", MinIdleSecs: 10}, minter, backend); err == nil {
		t.Fatal("expected min_idle_secs < 30 to fail")
	}

	daemon, err := NewCIDaemon(CIDaemonConfig{
		WebhookSecret:  "top-secret-hmac",
		AcceptedLabels: map[string]bool{"compiler-ci": true, "fc-cloud-ci": true},
		MaxSlots:       4,
		MinIdleSecs:    300,
		GoldenDir:      filepath.Join(tmp, "golden"),
		WorkDir:        filepath.Join(tmp, "work"),
	}, minter, backend)
	if err != nil {
		t.Fatalf("NewCIDaemon: %v", err)
	}
	daemon.Now = func() time.Time { return now }

	srv := httptest.NewServer(daemon.Handler())
	defer srv.Close()

	// Bad method & bad signature rejected
	if resp, err := http.Get(srv.URL + "/webhook/github"); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET webhook, got err=%v", err)
	}
	if resp, err := http.Post(srv.URL+"/webhook/github", "application/json", strings.NewReader(`{}`)); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unsigned webhook, got err=%v", err)
	}

	// Signed ping succeeds
	pingBody := []byte(`{"zen":"zero-yaml"}`)
	pingReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhook/github", bytes.NewReader(pingBody))
	pingReq.Header.Set("X-GitHub-Event", "ping")
	pingReq.Header.Set("X-Hub-Signature-256", signWebhookBody("top-secret-hmac", pingBody))
	if resp, err := http.DefaultClient.Do(pingReq); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("ping failed: err=%v", err)
	}

	// Signed workflow_job.queued boots isolated slot #1 and mints JIT config
	qBody := []byte(`{"action":"queued","workflow_job":{"id":777,"run_id":88,"name":"prove","labels":["self-hosted","compiler-ci"]},"repository":{"full_name":"Imagine-27/compiler"}}`)
	qReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhook/github", bytes.NewReader(qBody))
	qReq.Header.Set("X-GitHub-Event", "workflow_job")
	qReq.Header.Set("X-Hub-Signature-256", signWebhookBody("top-secret-hmac", qBody))
	qResp, err := http.DefaultClient.Do(qReq)
	if err != nil || qResp.StatusCode != http.StatusCreated {
		t.Fatalf("queued webhook failed: status=%v err=%v", qResp, err)
	}
	_ = qResp.Body.Close()

	if len(backend.booted) != 1 || backend.booted[0].BridgeName != "fcbr1" || backend.payloads[0].EncodedJITConfig != "JIT_BASE64_EPHEMERAL_PAYLOAD" {
		t.Fatalf("unexpected booted slot/payload: booted=%+v payloads=%+v", backend.booted, backend.payloads)
	}

	// While slot #1 is running, /health must report idle_drain_ready=false
	now = now.Add(10 * time.Minute)
	hResp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	var hData map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&hData)
	_ = hResp.Body.Close()
	if hData["idle_drain_ready"] != false || hData["active_slots"] != float64(1) {
		t.Fatalf("host must not drain while slot 1 is running: %+v", hData)
	}

	// Signed workflow_job.completed tears down slot #1, and after 300s idle_drain_ready becomes true
	cBody := []byte(`{"action":"completed","workflow_job":{"id":777,"run_id":88,"labels":["self-hosted","compiler-ci"]},"repository":{"full_name":"Imagine-27/compiler"}}`)
	cReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhook/github", bytes.NewReader(cBody))
	cReq.Header.Set("X-GitHub-Event", "workflow_job")
	cReq.Header.Set("X-Hub-Signature-256", signWebhookBody("top-secret-hmac", cBody))
	cResp, err := http.DefaultClient.Do(cReq)
	if err != nil || cResp.StatusCode != http.StatusOK {
		t.Fatalf("completed webhook failed: err=%v", err)
	}
	_ = cResp.Body.Close()
	if len(backend.tornDown) != 1 {
		t.Fatalf("expected 1 torn down slot, got %d", len(backend.tornDown))
	}

	now = now.Add(305 * time.Second)
	if drainOK, active, starting, idleSecs := daemon.ShouldShutdownIdle(); !drainOK || active != 0 || starting != 0 || idleSecs < 300 {
		t.Fatalf("expected host ready to scale to zero after 305s idle: ok=%v active=%d start=%d idle=%d", drainOK, active, starting, idleSecs)
	}

	// 2. Real Unix domain socket Firecracker virtio-vsock CONNECT 10443 handshake (#2)
	sockPath := filepath.Join(os.TempDir(), "fc-vsock-jit-test.sock")
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}()

	gotPayloadCh := make(chan JITRunnerPayload, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		if strings.HasPrefix(string(buf[:n]), "CONNECT 10443\n") {
			_, _ = conn.Write([]byte("OK 10443\n"))
			n2, _ := conn.Read(buf)
			var p JITRunnerPayload
			if json.Unmarshal(bytes.TrimSpace(buf[:n2]), &p) == nil {
				gotPayloadCh <- p
			}
		}
	}()

	inj := UnixVsockInjector{}
	if err := inj.InjectJIT(context.Background(), sockPath, 10443, JITRunnerPayload{
		Slot:             1,
		JobID:            777,
		Repo:             "Imagine-27/compiler",
		RunnerName:       "fc-graviton-s01",
		EncodedJITConfig: "SECRET_IN_RAM_ONLY",
		Ephemeral:        false, // non-ephemeral must be rejected by JitDeliverySafe!
	}); err == nil {
		t.Fatal("expected non-ephemeral JIT payload to be rejected by JitDeliverySafe")
	}

	if err := inj.InjectJIT(context.Background(), sockPath, 10443, JITRunnerPayload{
		Slot:             1,
		JobID:            777,
		Repo:             "Imagine-27/compiler",
		RunnerName:       "fc-graviton-s01",
		EncodedJITConfig: "SECRET_IN_RAM_ONLY",
		Ephemeral:        true,
	}); err != nil {
		t.Fatalf("UnixVsockInjector.InjectJIT: %v", err)
	}
	select {
	case got := <-gotPayloadCh:
		if got.EncodedJITConfig != "SECRET_IN_RAM_ONLY" || !got.Ephemeral {
			t.Fatalf("unexpected vsock payload: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for vsock JIT payload")
	}
}

func TestGravitonSpotCloudFormationAndRepoCutover(t *testing.T) {
	cfg := DefaultGravitonSpotStackConfig()
	bootScript, berr := BuildGravitonBootScript(cfg)
	if berr != nil || !strings.Contains(bootScript, "echo 0 > /sys/module/kvm/parameters/halt_poll_ns") {
		t.Fatalf("BuildGravitonBootScript missing halt_poll_ns=0 clamp: err=%v\n%s", berr, bootScript)
	}
	raw, err := EmitGravitonSpotCloudFormation(cfg)
	if err != nil {
		t.Fatalf("EmitGravitonSpotCloudFormation: %v", err)
	}
	s := string(raw)
	for _, want := range []string{
		`"InstanceType": "c8g.metal-24xl"`,
		`"MarketType": "spot"`,
		`"MaxPrice": "3.00"`,
		`"InstanceInitiatedShutdownBehavior": "terminate"`,
		`"SecurityGroupIngress": []`,
		`"HttpTokens": "required"`,
		`"IdleComputeCostUSD"`,
		`/sys/module/kvm/parameters/halt_poll_ns`,
		`local NVMe/ext4 storage`,
		PinnedFirecrackerARM64SHA256,
		PinnedGuestKernelSHA256,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("synthesized CloudFormation missing %q:\n%s", want, s)
		}
	}

	// Reject non-metal instance, x86 arch, inbound ports, or budget overrun
	badNonMetal := cfg
	badNonMetal.InstanceType = "c8g.2xlarge"
	if _, err := EmitGravitonSpotCloudFormation(badNonMetal); err == nil {
		t.Fatal("expected virtualized Graviton (non-.metal) to be rejected by GravitonMetalValid")
	}
	badIntel := cfg
	badIntel.InstanceType = "c8i.metal-24xl"
	if _, err := EmitGravitonSpotCloudFormation(badIntel); err == nil {
		t.Fatal("expected non-Graviton instance prefix to be rejected")
	}
	badSpend := cfg
	badSpend.MaxPriceCentsPerHr = 500
	badSpend.MaxUptimeMins = 60
	badSpend.SpendCapCents = 300
	if _, err := EmitGravitonSpotCloudFormation(badSpend); err == nil {
		t.Fatal("expected budget overrun to be rejected by SpendWithinCap")
	}
	badInbound := cfg
	badInbound.InboundPorts = 22
	if _, err := EmitGravitonSpotCloudFormation(badInbound); err == nil {
		t.Fatal("expected open SSH inbound port to be rejected by GravitonMetalValid")
	}

	// Multi-repo label cutover table (#6): 8 total code repos (7 Linux Firecracker fleet + 1 macOS-flagged desktop repo)
	cutover := DefaultRepoLabelCutover()
	if len(cutover) != 8 {
		t.Fatalf("expected 8 migrated repos from workstation, got %d", len(cutover))
	}
	fleet := DefaultCodeRepoFleet()
	if len(fleet) != 7 {
		t.Fatalf("expected 7 Linux Firecracker code repos, got %d", len(fleet))
	}
	for _, row := range cutover {
		if !strings.HasPrefix(row.RetiredHostRunner, "workstation-") || row.TargetPool != "fc-compose-graviton-spot" {
			t.Fatalf("unexpected cutover row: %+v", row)
		}
	}
}

func TestCIEdgeCasesAndErrorPaths(t *testing.T) {
	// Webhook HMAC edge cases
	if VerifyGitHubWebhookSignature("", []byte("{}"), "sha256=deadbeef") {
		t.Fatal("empty secret must fail")
	}
	if VerifyGitHubWebhookSignature("sec", []byte("{}"), "sha256=not_hex") {
		t.Fatal("invalid hex must fail")
	}

	// GitHubRESTJITMinter error branches
	ctx := context.Background()
	if _, err := (GitHubRESTJITMinter{}).MintJITConfig(ctx, "Imagine-27/compiler", "r1", []string{"self-hosted"}); err == nil {
		t.Fatal("missing token must fail")
	}
	if _, err := (GitHubRESTJITMinter{Token: "t"}).MintJITConfig(ctx, "badrepo", "r1", nil); err == nil {
		t.Fatal("invalid owner/repo must fail")
	}

	mode := "500"
	badGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case "500":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "badjson":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("{not-json"))
		case "empty":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"encoded_jit_config":"   "}`))
		}
	}))
	defer badGH.Close()

	m := GitHubRESTJITMinter{BaseURL: badGH.URL, Token: "tok"}
	if _, err := m.MintJITConfig(ctx, "Imagine-27/compiler", "r1", []string{"self-hosted"}); err == nil {
		t.Fatal("expected HTTP 500 error")
	}
	mode = "badjson"
	if _, err := m.MintJITConfig(ctx, "Imagine-27/compiler", "r1", []string{"self-hosted"}); err == nil {
		t.Fatal("expected invalid JSON error")
	}
	mode = "empty"
	if _, err := m.MintJITConfig(ctx, "Imagine-27/compiler", "r1", []string{"self-hosted"}); err == nil {
		t.Fatal("expected empty encoded_jit_config error")
	}

	// UnixVsockInjector error branches (dial failure + rejected handshake with deadline)
	inj := UnixVsockInjector{}
	if err := inj.InjectJIT(ctx, "/tmp/nonexistent-fc-vsock-99999.sock", 10443, JITRunnerPayload{Ephemeral: true}); err == nil {
		t.Fatal("expected dial error on missing vsock path")
	}
	rejPath := filepath.Join(os.TempDir(), "fc-vsock-rej-test.sock")
	_ = os.Remove(rejPath)
	rln, err := net.Listen("unix", rejPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = rln.Close()
		_ = os.Remove(rejPath)
	}()
	go func() {
		conn, aerr := rln.Accept()
		if aerr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		buf := make([]byte, 128)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte("ERR denied\n"))
	}()
	dctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := inj.InjectJIT(dctx, rejPath, 10443, JITRunnerPayload{Ephemeral: true}); err == nil {
		t.Fatal("expected rejected vsock handshake error")
	}

	// CIDaemon branch coverage: invalid maxSlots, default labels, ignored events/labels, noop action, full slots, minter fail, backend fail
	if _, err := NewCIDaemon(CIDaemonConfig{WebhookSecret: "sec", MaxSlots: 99}, m, nil); err == nil {
		t.Fatal("expected MaxSlots=99 to fail")
	}
	backend := &fakeSlotBackend{bootErr: os.ErrPermission}
	okGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"encoded_jit_config":"JIT_OK"}`))
	}))
	defer okGH.Close()
	okMinter := GitHubRESTJITMinter{BaseURL: okGH.URL, Token: "tok"}

	d, err := NewCIDaemon(CIDaemonConfig{
		WebhookSecret: "sec",
		MaxSlots:      1,
		GoldenDir:     t.TempDir(),
		WorkDir:       t.TempDir(),
	}, okMinter, backend)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d.Handler())
	defer srv.Close()

	postSigned := func(event string, payload string) int {
		b := []byte(payload)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhook/github", bytes.NewReader(b))
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-Hub-Signature-256", signWebhookBody("sec", b))
		resp, rerr := http.DefaultClient.Do(req)
		if rerr != nil {
			t.Fatal(rerr)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if code := postSigned("push", `{}`); code != http.StatusAccepted {
		t.Fatalf("expected 202 for non-workflow_job event, got %d", code)
	}
	if code := postSigned("workflow_job", `{bad-json`); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad JSON, got %d", code)
	}
	if code := postSigned("workflow_job", `{"action":"queued","workflow_job":{"id":1,"labels":[]}}`); code != http.StatusAccepted {
		t.Fatalf("expected 202 for empty labels, got %d", code)
	}
	if code := postSigned("workflow_job", `{"action":"in_progress","workflow_job":{"id":1,"labels":["self-hosted"]}}`); code != http.StatusOK {
		t.Fatalf("expected 200 noop for in_progress, got %d", code)
	}
	// Backend bootErr triggers 500 and releases slot
	if code := postSigned("workflow_job", `{"action":"queued","workflow_job":{"id":10,"run_id":1,"labels":["self-hosted"]},"repository":{"full_name":"Imagine-27/compiler"}}`); code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when backend fails, got %d", code)
	}
	// Minter error triggers 502 and releases slot
	d.Minter = m
	if code := postSigned("workflow_job", `{"action":"queued","workflow_job":{"id":11,"run_id":1,"labels":["self-hosted"]},"repository":{"full_name":"Imagine-27/compiler"}}`); code != http.StatusBadGateway {
		t.Fatalf("expected 502 when minter fails, got %d", code)
	}
	// Boot 1 slot cleanly, then verify 2nd concurrent job returns 503 busy
	backend.bootErr = nil
	d.Minter = okMinter
	if code := postSigned("workflow_job", `{"action":"queued","workflow_job":{"id":12,"run_id":1,"labels":["self-hosted"]},"repository":{"full_name":"Imagine-27/compiler"}}`); code != http.StatusCreated {
		t.Fatalf("expected 201 on slot 1, got %d", code)
	}
	if code := postSigned("workflow_job", `{"action":"queued","workflow_job":{"id":13,"run_id":1,"labels":["self-hosted"]},"repository":{"full_name":"Imagine-27/storage"}}`); code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when all slots busy, got %d", code)
	}

	// GravitonSpotStackConfig additional validation branches & NewClusterOrchestrator constructor
	cfg := DefaultGravitonSpotStackConfig()
	for _, validInst := range []string{"c7g.metal", "c9g.metal-48xl", "m7g.metal", "r8g.metal-24xl"} {
		c2 := cfg
		c2.InstanceType = validInst
		if err := c2.Validate(); err != nil {
			t.Fatalf("expected %s to validate: %v", validInst, err)
		}
	}
	cEmpty := cfg
	cEmpty.StackName = ""
	if _, err := BuildGravitonBootScript(cEmpty); err == nil {
		t.Fatal("expected empty StackName to fail")
	}
	cSlots := cfg
	cSlots.MaxSlots = 99
	if err := cSlots.Validate(); err == nil {
		t.Fatal("expected MaxSlots=99 to fail")
	}
	cIdle := cfg
	cIdle.MinIdleSecs = 5
	if err := cIdle.Validate(); err == nil {
		t.Fatal("expected MinIdleSecs=5 to fail")
	}
	co := NewClusterOrchestrator(DefaultConfig(t.TempDir()))
	if co == nil || co.Orch == nil {
		t.Fatal("expected non-nil ClusterOrchestrator")
	}
}

type fakeHostCmdRunner struct {
	cmds []string
}

func (f *fakeHostCmdRunner) Run(_ context.Context, name string, args ...string) error {
	f.cmds = append(f.cmds, name+" "+strings.Join(args, " "))
	return nil
}

func (f *fakeHostCmdRunner) StartDaemon(_ context.Context, logPath string, name string, args ...string) (int, func() error, error) {
	f.cmds = append(f.cmds, name+" "+strings.Join(args, " "))
	var content string
	if strings.Contains(logPath, "migrate.log") {
		content = "FC_MIGRATE_DONE slot=1\n"
	} else if strings.Contains(logPath, "gh-runner.log") {
		content = "FC_RUNNER_VSOCK_LISTENING cid=127 port=10443\n"
		// Read exact Vsock.UDSPath from the generated Firecracker VM config JSON
		vsockPath := strings.TrimSuffix(logPath, ".log") + ".vsock"
		if len(args) > 0 {
			if rawCfg, rerr := os.ReadFile(args[len(args)-1]); rerr == nil {
				var vmCfg FirecrackerSlotVMConfig
				if json.Unmarshal(rawCfg, &vmCfg) == nil && vmCfg.Vsock.UDSPath != "" {
					vsockPath = vmCfg.Vsock.UDSPath
				}
			}
		}
		_ = os.Remove(vsockPath)
		ln, err := net.Listen("unix", vsockPath)
		if err == nil {
			go func() {
				conn, aerr := ln.Accept()
				if aerr != nil {
					_ = ln.Close()
					return
				}
				defer func() {
					_ = conn.Close()
					_ = ln.Close()
				}()
				buf := make([]byte, 4096)
				n, _ := conn.Read(buf)
				if strings.HasPrefix(string(buf[:n]), "CONNECT 10443\n") {
					_, _ = conn.Write([]byte("OK 10443\n"))
					n2, _ := conn.Read(buf)
					var p JITRunnerPayload
					_ = json.Unmarshal(bytes.TrimSpace(buf[:n2]), &p)
					proof := GuestJITExecutionProof{
						Slot:               p.Slot,
						JobID:              p.JobID,
						Repo:               p.Repo,
						RunnerName:         p.RunnerName,
						Labels:             p.Labels,
						GuestIP:            "172.16.1.21",
						GuestCID:           127,
						VsockPort:          10443,
						Ephemeral:          true,
						TokenOnDisk:        false,
						SiblingsVerified:   []string{"microvm-kernel", "postgres", "chain-node", "api"},
						AllSiblingsHealthy: true,
					}
					raw, _ := json.Marshal(proof)
					_, _ = conn.Write(append(raw, '\n'))
					if p.ExecCommand != "" {
						lf, ferr := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
						if ferr == nil {
							_, _ = lf.WriteString("\nFC_EXEC_BEGIN\nEXEC_OK:" + p.ExecCommand + "\nFC_EXEC_EXIT code=0\n")
							_ = lf.Close()
						}
					}
				}
			}()
		}
	}
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	_ = os.WriteFile(logPath, []byte(content), 0o644)
	return 4242, func() error { return nil }, nil
}

type alwaysHealthyProber struct{}

func (alwaysHealthyProber) Probe(_ context.Context, _ ServiceSpec) error { return nil }

type alwaysFailingProber struct{}

func (alwaysFailingProber) Probe(_ context.Context, _ ServiceSpec) error {
	return os.ErrDeadlineExceeded
}

func TestKVMSlotBackendSmokeAndMultiRepoPoller(t *testing.T) {
	if _, err := NewKVMFirecrackerSlotBackend("", "", 1, 256); err == nil {
		t.Fatal("expected empty kernelPath to fail")
	}
	if _, err := NewKVMFirecrackerSlotBackend("", "/vmlinux", 0, 256); err == nil {
		t.Fatal("expected invalid vcpu=0 to fail")
	}

	tmp := t.TempDir()
	golden := filepath.Join(tmp, "golden")
	work := filepath.Join(tmp, "work")
	if err := os.MkdirAll(golden, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, svc := range []string{"microvm-kernel", "postgres", "chain-node", "migrate", "api", "gh-runner"} {
		if err := os.WriteFile(filepath.Join(golden, svc+".ext4"), []byte("ext4"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	kvm, err := NewKVMFirecrackerSlotBackend("/usr/local/bin/firecracker", "/tmp/vmlinux", 1, 128)
	if err != nil {
		t.Fatalf("NewKVMFirecrackerSlotBackend: %v", err)
	}
	fakeRunner := &fakeHostCmdRunner{}
	kvm.Runner = fakeRunner
	kvm.Prober = alwaysHealthyProber{}
	kvm.ReadyTimeout = 2 * time.Second
	kvm.PollInterval = 10 * time.Millisecond

	rep, err := RunCISmokeE2E(context.Background(), kvm, 1, 55001, "Imagine-27/fc-cloud", golden, work)
	if err != nil {
		t.Fatalf("RunCISmokeE2E: %v", err)
	}
	if !rep.TornDown || rep.MicroVMCount != 6 || !rep.Proof.AllSiblingsHealthy || rep.FleetRepos != 7 {
		t.Fatalf("unexpected smoke report: %+v", rep)
	}
	if got := LabelsForRepo("Imagine-27/ledger"); len(got) == 0 || got[len(got)-1] != "ledger-ci" {
		t.Fatalf("unexpected LabelsForRepo(Imagine-27/ledger): %v", got)
	}
	if got := LabelsForRepo("unknown/repo"); len(got) != 4 {
		t.Fatalf("unexpected fallback LabelsForRepo: %v", got)
	}

	// InjectAndVerifyJIT guard checks (non-ephemeral, token_on_disk=true, siblings unhealthy)
	if _, err := InjectAndVerifyJIT(context.Background(), "/tmp/none.sock", 10443, JITRunnerPayload{Ephemeral: false}); err == nil {
		t.Fatal("expected non-ephemeral payload to fail JitDeliverySafe")
	}
	if _, err := InjectAndVerifyJIT(context.Background(), "/tmp/none-missing.sock", 10443, JITRunnerPayload{Ephemeral: true}); err == nil {
		t.Fatal("expected missing socket dial error")
	}
	for _, tc := range []struct {
		name  string
		reply string
	}{
		{"bad-handshake", "ERR no\n"},
		{"token-on-disk", "OK 10443\n" + `{"token_on_disk":true,"all_siblings_healthy":true}` + "\n"},
		{"unhealthy-siblings", "OK 10443\n" + `{"token_on_disk":false,"all_siblings_healthy":false}` + "\n"},
	} {
		sp := filepath.Join("/tmp", "fc-inj-"+tc.name+".sock")
		_ = os.Remove(sp)
		sln, lerr := net.Listen("unix", sp)
		if lerr != nil {
			t.Fatal(lerr)
		}
		replyStr := tc.reply
		go func() {
			defer func() {
				_ = sln.Close()
				_ = os.Remove(sp)
			}()
			c, aerr := sln.Accept()
			if aerr != nil {
				return
			}
			defer func() { _ = c.Close() }()
			buf := make([]byte, 512)
			_, _ = c.Read(buf)
			lines := strings.SplitAfterN(replyStr, "\n", 2)
			_, _ = c.Write([]byte(lines[0]))
			if len(lines) == 2 && strings.HasPrefix(lines[0], "OK ") {
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte(lines[1]))
			}
		}()
		tctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, jerr := InjectAndVerifyJIT(tctx, sp, 10443, JITRunnerPayload{Ephemeral: true})
		cancel()
		if jerr == nil {
			t.Fatalf("expected %s to fail InjectAndVerifyJIT", tc.name)
		}
	}

	// ExecHostCommandRunner & BootSlot error paths
	execR := ExecHostCommandRunner{}
	if err := execR.Run(context.Background(), "true"); err != nil {
		t.Fatalf("ExecHostCommandRunner.Run(true): %v", err)
	}
	if err := execR.Run(context.Background(), "false"); err == nil {
		t.Fatal("expected ExecHostCommandRunner.Run(false) to fail")
	}
	pid, stopDaemon, derr := execR.StartDaemon(context.Background(), filepath.Join(tmp, "sleep.log"), "sleep", "5")
	if derr != nil || pid <= 0 {
		t.Fatalf("StartDaemon(sleep): pid=%d err=%v", pid, derr)
	}
	_ = stopDaemon()

	// Missing golden rootfs must fail cleanly in BootSlot
	if _, err := RunCISmokeE2E(context.Background(), kvm, 1, 55002, "Imagine-27/fc-cloud", filepath.Join(tmp, "missing-golden"), work); err == nil {
		t.Fatal("expected missing golden rootfs to fail")
	}
	// Invalid slot & readiness timeout paths
	if err := kvm.BootSlot(context.Background(), CISlotPlan{Slot: 0}, JITRunnerPayload{Ephemeral: true}); err == nil {
		t.Fatal("expected invalid slot 0 to fail BootSlot")
	}
	timeoutKVM, _ := NewKVMFirecrackerSlotBackend("", "/tmp/vmlinux", 1, 128)
	timeoutKVM.Runner = &fakeHostCmdRunner{}
	timeoutKVM.Prober = alwaysFailingProber{}
	timeoutKVM.ReadyTimeout = 15 * time.Millisecond
	timeoutKVM.PollInterval = 5 * time.Millisecond
	if _, err := RunCISmokeE2E(context.Background(), timeoutKVM, 1, 55003, "Imagine-27/fc-compose", golden, work); err == nil {
		t.Fatal("expected unprobed microVM to hit ReadyTimeout and tear down")
	}

	// MultiRepoFleetPoller outbound zero-inbound polling across multiple repos
	if _, err := NewMultiRepoFleetPoller("", 4, golden, work, nil, nil); err == nil {
		t.Fatal("expected empty token to fail")
	}
	ghFleet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs") && strings.Contains(r.URL.Path, "Imagine-27/fc-cloud"):
			_, _ = w.Write([]byte(`{"workflow_runs":[{"id":901}]}`))
		case strings.HasSuffix(r.URL.Path, "/actions/runs/901/jobs"):
			_, _ = w.Write([]byte(`{"jobs":[{"id":7701,"name":"prove","status":"queued","labels":["self-hosted","fc-cloud-ci"]},{"id":7702,"name":"ios","status":"queued","labels":["self-hosted","macOS","fc-cloud-ci"]}]}`))
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
		case strings.HasSuffix(r.URL.Path, "/actions/runners/generate-jitconfig"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"encoded_jit_config":"FLEET_JIT_TOKEN"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghFleet.Close()

	fb := &fakeSlotBackend{}
	minter := GitHubRESTJITMinter{BaseURL: ghFleet.URL, Token: "ghs_fleet", Client: ghFleet.Client()}
	poller, err := NewMultiRepoFleetPoller("ghs_fleet", 4, golden, work, minter, fb)
	if err != nil {
		t.Fatalf("NewMultiRepoFleetPoller: %v", err)
	}
	poller.BaseURL = ghFleet.URL
	poller.Client = ghFleet.Client()

	booted, err := poller.PollOnce(context.Background())
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(booted) != 1 || booted[0].Repo != "Imagine-27/fc-cloud" || booted[0].JobID != 7701 {
		t.Fatalf("expected exactly 1 Linux fc-cloud-ci job booted (macOS skipped), got %+v", booted)
	}
	// Second PollOnce must skip already-dispatched job 7701
	booted2, err := poller.PollOnce(context.Background())
	if err != nil || len(booted2) != 0 {
		t.Fatalf("expected 0 duplicate dispatches, got %+v err=%v", booted2, err)
	}
	// Poller invalid maxSlots, busy slot cap, & HTTP error propagation
	if _, err := NewMultiRepoFleetPoller("ghs_fleet", 99, golden, work, nil, nil); err == nil {
		t.Fatal("expected invalid maxSlots=99 to fail")
	}
	poller1, _ := NewMultiRepoFleetPoller("ghs_fleet", 1, golden, work, GitHubRESTJITMinter{BaseURL: "http://127.0.0.1:1", Token: "t"}, fb)
	poller1.BaseURL = ghFleet.URL
	poller1.Client = ghFleet.Client()
	if _, err := poller1.PollOnce(context.Background()); err == nil {
		t.Fatal("expected minter failure to release slot and return error")
	}
	_, _ = poller1.Allocator.Acquire(1111, "Imagine-27/compiler", time.Now())
	poller1.Minter = minter
	if busyBooted, err := poller1.PollOnce(context.Background()); err != nil || len(busyBooted) != 0 {
		t.Fatalf("expected busy 1-slot poller to defer queued jobs cleanly: booted=%+v err=%v", busyBooted, err)
	}
	poller1.Allocator.Release(1111, time.Now())
	fb.bootErr = os.ErrPermission
	if _, err := poller1.PollOnce(context.Background()); err == nil {
		t.Fatal("expected backend boot error in PollOnce to release slot and return error")
	}
	fb.bootErr = nil
	poller.BaseURL = "http://127.0.0.1:1"
	if _, err := poller.PollOnce(context.Background()); err == nil {
		t.Fatal("expected unreachable BaseURL to return error")
	}
	if jobMatchesRepoLabels(nil, []string{"self-hosted"}) || jobMatchesRepoLabels([]string{"self-hosted", "missing-label"}, []string{"self-hosted"}) {
		t.Fatal("expected unmatched labels to return false")
	}
	// Verify tcp:// HealthURL support in NetHealthProber & KVM OnSlotExited poller hook
	kvmPoller, kperr := NewMultiRepoFleetPoller("ghs_fleet", 2, golden, work, minter, kvm)
	if kperr != nil || kvm.OnSlotExited == nil {
		t.Fatalf("expected KVM poller to wire OnSlotExited: err=%v", kperr)
	}
	_, _ = kvmPoller.Allocator.Acquire(8801, "Imagine-27/storage", time.Now())
	kvm.OnSlotExited(CISlotPlan{Slot: 1, JobID: 8801})
	doneLog := filepath.Join(tmp, "runner-done.log")
	_ = os.WriteFile(doneLog, []byte("FC_RUNNER_EXEC_DONE slot=1 job=8801\n"), 0o644)
	kvm.mu.Lock()
	kvm.activeVMs[2] = []runningSlotVM{{node: CISlotNode{ServiceID: 11, Name: "gh-runner", Layer: 4}, pid: 1}}
	kvm.mu.Unlock()
	kvm.watchEphemeralRunnerExit(CISlotPlan{Slot: 2, JobID: 8802, BridgeName: "fcbr2"}, doneLog)

	tcpLn, terr := net.Listen("tcp", "127.0.0.1:0")
	if terr != nil {
		t.Fatal(terr)
	}
	defer func() { _ = tcpLn.Close() }()
	if perr := (NetHealthProber{}).Probe(context.Background(), ServiceSpec{ID: 1, Name: "postgres", Port: 55432, HealthURL: "tcp://" + tcpLn.Addr().String()}); perr != nil {
		t.Fatalf("expected tcp:// HealthURL probe to succeed: %v", perr)
	}

	// Verify SetMinSlot expands maxSlots when minSlot > maxSlots (-min-slot 4 -max-slots 1)
	shardedAlloc, serr := NewSlotAllocator(1)
	if serr != nil {
		t.Fatalf("NewSlotAllocator(1): %v", serr)
	}
	shardedAlloc.SetMinSlot(4)
	gotSlot, aerr := shardedAlloc.Acquire(9401, "Imagine-27/kernel", time.Now())
	if aerr != nil || gotSlot != 4 {
		t.Fatalf("expected SetMinSlot(4) on maxSlots=1 to allocate slot 4 (never clobbering slot 1), got slot=%d err=%v", gotSlot, aerr)
	}
	if _, busyErr := shardedAlloc.Acquire(9402, "Imagine-27/storage", time.Now()); busyErr == nil {
		t.Fatal("expected single-slot shard [4..4] to reject second concurrent lease")
	}

	// Verify SingleVMRunnerTopology & TopologyForRepo routing
	singleSpecs := SingleVMRunnerTopology()
	if len(singleSpecs) != 1 || singleSpecs[0].ID != ServiceIDGHRunner {
		t.Fatalf("expected 1-node gh-runner topology, got %+v", singleSpecs)
	}
	if len(TopologyForRepo("Imagine-27/kernel")) != 1 || len(TopologyForRepo("Imagine-27/fc-cloud")) != 1 || len(TopologyForRepo("Imagine-27/ledger")) != 6 {
		t.Fatalf("unexpected TopologyForRepo sizes: kernel=%d fc-cloud=%d ledger=%d", len(TopologyForRepo("Imagine-27/kernel")), len(TopologyForRepo("Imagine-27/fc-cloud")), len(TopologyForRepo("Imagine-27/ledger")))
	}
	runnerOnlyGolden := filepath.Join(tmp, "runner-only-golden")
	_ = os.MkdirAll(runnerOnlyGolden, 0o755)
	_ = os.WriteFile(filepath.Join(runnerOnlyGolden, "gh-runner.ext4"), []byte("ext4"), 0o644)
	if got := resolveExecTopology("Imagine-27/ledger", runnerOnlyGolden); len(got) != 1 {
		t.Fatalf("expected resolveExecTopology fallback to 1-VM runner when sibling images absent, got %d", len(got))
	}
	if got := resolveExecTopology("Imagine-27/ledger", golden); len(got) != 6 {
		t.Fatalf("expected resolveExecTopology to keep 6-VM topology when all sibling images exist, got %d", len(got))
	}

	// Verify RunCIExec (in-cloud /dev/kvm Firecracker microVM command streaming over virtio-vsock 10443)
	if _, code, err := RunCIExec(context.Background(), kvm, 1, 56001, "Imagine-27/kernel", golden, work, "", "   ", nil); err == nil || code != 2 {
		t.Fatalf("expected empty execCmd to return code=2 error, got code=%d err=%v", code, err)
	}
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module example\n"), 0o644)
	var execOut bytes.Buffer
	kvm.ScratchSizeMiB = 1
	kvm.ExportDir = filepath.Join(tmp, "exported")
	execRep, execCode, execErr := RunCIExec(context.Background(), kvm, 1, 56002, "Imagine-27/kernel", golden, work, wsDir, "go test ./...", &execOut)
	kvm.ExportDir = ""
	if execErr != nil || execCode != 0 || !execRep.TornDown || execRep.MicroVMCount != 1 {
		t.Fatalf("RunCIExec failed: code=%d err=%v rep=%+v", execCode, execErr, execRep)
	}
	if !strings.Contains(execOut.String(), "EXEC_OK:go test ./...") {
		t.Fatalf("expected live guest console output in execOut, got: %s", execOut.String())
	}
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, code, err := RunCIExec(cctx, kvm, 99, 56003, "Imagine-27/kernel", golden, work, "", "echo hi", nil); err == nil || code == 0 {
		t.Fatal("expected invalid slot 99 in RunCIExec to fail")
	}
	if _, code, err := RunCIExec(context.Background(), kvm, 1, 56004, "Imagine-27/kernel", filepath.Join(tmp, "missing-golden"), work, "", "echo hi", nil); err == nil || code == 0 {
		t.Fatal("expected missing golden dir in RunCIExec to fail")
	}
	kvm.ScratchSizeMiB = 0
	if _, code, err := RunCIExec(cctx, kvm, 1, 56005, "Imagine-27/kernel", golden, work, "", "echo never", nil); err == nil || code == 0 {
		t.Fatal("expected cancelled context in RunCIExec to fail")
	}
}

func TestClampKVMHaltPollAndLocalExt4Staging(t *testing.T) {
	tmp := t.TempDir()

	// 1. ClampKVMHaltPoll: missing path is a safe no-op; non-zero clamps to "0\n"; already "0" succeeds without write.
	if clamped, err := ClampKVMHaltPoll(filepath.Join(tmp, "absent-halt-poll")); err != nil || clamped {
		t.Fatalf("missing halt_poll_ns must return (false, nil), got (%v, %v)", clamped, err)
	}
	hpPath := filepath.Join(tmp, "halt_poll_ns")
	if err := os.WriteFile(hpPath, []byte("200000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if clamped, err := ClampKVMHaltPoll(hpPath); err != nil || !clamped {
		t.Fatalf("ClampKVMHaltPoll failed: clamped=%v err=%v", clamped, err)
	}
	rawHP, _ := os.ReadFile(hpPath)
	if strings.TrimSpace(string(rawHP)) != "0" {
		t.Fatalf("expected halt_poll_ns clamped to 0, got %q", string(rawHP))
	}
	// Already 0 on a read-only file succeeds without trying to write.
	_ = os.Chmod(hpPath, 0o444)
	if clamped, err := ClampKVMHaltPoll(hpPath); err != nil || !clamped {
		t.Fatalf("already-zero halt_poll_ns should return (true, nil), got (%v, %v)", clamped, err)
	}
	// Non-zero on an unwritable file (when non-root) returns an error cleanly; directory path returns read error.
	if os.Geteuid() != 0 {
		roNonZero := filepath.Join(tmp, "ro_halt_poll_ns")
		_ = os.WriteFile(roNonZero, []byte("200000\n"), 0o444)
		if clamped, err := ClampKVMHaltPoll(roNonZero); err == nil || clamped {
			t.Fatalf("expected unwritable non-zero halt_poll_ns error, got (%v, %v)", clamped, err)
		}
	}
	if _, err := ClampKVMHaltPoll(tmp); err == nil {
		t.Fatal("expected directory path to fail ClampKVMHaltPoll read")
	}

	// 2. MountFSTypeForPath & IsSharedOrNetworkFSType
	sharedDir := filepath.Join(tmp, "virtiofs-share")
	localStage := filepath.Join(tmp, "local-nvme")
	_ = os.MkdirAll(sharedDir, 0o755)
	procMounts := "/dev/nvme0n1p1 / ext4 rw,relatime 0 0\n" +
		"hostshare " + strings.ReplaceAll(sharedDir, " ", `\040`) + " virtiofs rw,relatime 0 0\n" +
		"nas:/vol /mnt/nfs\\040share nfs4 ro 0 0\n"
	if got := MountFSTypeForPath(filepath.Join(sharedDir, "gh-runner.ext4"), procMounts); got != "virtiofs" {
		t.Fatalf("expected virtiofs mount detection, got %q", got)
	}
	if got := MountFSTypeForPath(filepath.Join(localStage, "gh-runner.ext4"), procMounts); got != "ext4" {
		t.Fatalf("expected ext4 root fallback detection, got %q", got)
	}
	if got := MountFSTypeForPath("/mnt/nfs share/img.ext4", procMounts); got != "nfs4" {
		t.Fatalf("expected octal-escaped nfs4 mount detection, got %q", got)
	}
	if MountFSTypeForPath("", procMounts) != "" || MountFSTypeForPath("/a", "") != "" {
		t.Fatal("empty target or procMounts must return empty fsType")
	}
	for _, sharedFS := range []string{"virtiofs", "9p", "nfs", "nfs4", "cifs", "smb", "fuse", "fuse.sshfs"} {
		if !IsSharedOrNetworkFSType(sharedFS) {
			t.Fatalf("expected %s to be detected as shared/network fs", sharedFS)
		}
	}
	for _, localFS := range []string{"ext4", "xfs", "btrfs", "tmpfs", "apfs", ""} {
		if IsSharedOrNetworkFSType(localFS) {
			t.Fatalf("expected %s to be treated as local fs", localFS)
		}
	}

	// 3. ValidateReadOnlyExt4Drive & StageReadOnlyExt4Local
	if _, err := ValidateReadOnlyExt4Drive(""); err == nil {
		t.Fatal("empty drive path must fail")
	}
	if _, err := ValidateReadOnlyExt4Drive(filepath.Join(tmp, "bad.raw")); err == nil {
		t.Fatal("non-.ext4 extension must fail")
	}
	emptyExt4 := filepath.Join(sharedDir, "empty.ext4")
	_ = os.WriteFile(emptyExt4, nil, 0o644)
	if _, _, err := StageReadOnlyExt4Local(emptyExt4, localStage, procMounts); err == nil {
		t.Fatal("zero-byte .ext4 image must fail")
	}

	srcImg := filepath.Join(sharedDir, "gh-runner.ext4")
	_ = os.WriteFile(srcImg, []byte("EXT4-GOLDEN-ROOTFS-PAYLOAD"), 0o644)

	// Already on local ext4 -> returns original path unstaged
	localDirect := filepath.Join(tmp, "direct.ext4")
	_ = os.WriteFile(localDirect, []byte("EXT4-LOCAL"), 0o644)
	if gotPath, staged, err := StageReadOnlyExt4Local(localDirect, localStage, procMounts); err != nil || staged || gotPath != localDirect {
		t.Fatalf("local ext4 drive must not copy: path=%q staged=%v err=%v", gotPath, staged, err)
	}

	// Missing stageDir or stageDir itself on virtiofs must fail closed
	if _, _, err := StageReadOnlyExt4Local(srcImg, "", procMounts); err == nil {
		t.Fatal("missing stageDir for virtiofs source must fail")
	}
	if _, _, err := StageReadOnlyExt4Local(srcImg, filepath.Join(sharedDir, "nested-stage"), procMounts); err == nil {
		t.Fatal("staging onto another virtiofs mount must fail")
	}

	// Stages cleanly onto local disk and reuses cached file on second call
	staged1, didStage1, err := StageReadOnlyExt4Local(srcImg, localStage, procMounts)
	if err != nil || !didStage1 || !strings.HasPrefix(staged1, localStage) {
		t.Fatalf("StageReadOnlyExt4Local first call: path=%q staged=%v err=%v", staged1, didStage1, err)
	}
	staged2, didStage2, err := StageReadOnlyExt4Local(srcImg, localStage, procMounts)
	if err != nil || !didStage2 || staged2 != staged1 {
		t.Fatalf("StageReadOnlyExt4Local cached call: path=%q staged=%v err=%v", staged2, didStage2, err)
	}

	// 4. End-to-end KVMFirecrackerSlotBackend bootSlot stages virtiofs golden + runner drives and clamps halt_poll_ns=0
	runnerImg := filepath.Join(sharedDir, "actions-runner.ext4")
	_ = os.WriteFile(runnerImg, []byte("EXT4-ACTIONS-RUNNER"), 0o644)
	hpSlot := filepath.Join(tmp, "slot_halt_poll_ns")
	_ = os.WriteFile(hpSlot, []byte("200000\n"), 0o644)

	kvm, err := NewKVMFirecrackerSlotBackend("firecracker", "/tmp/vmlinux", 1, 128)
	if err != nil {
		t.Fatal(err)
	}
	kvm.Runner = &fakeHostCmdRunner{}
	kvm.Prober = alwaysHealthyProber{}
	kvm.ReadyTimeout = 2 * time.Second
	kvm.PollInterval = 5 * time.Millisecond
	kvm.ScratchSizeMiB = 1
	kvm.HaltPollPath = hpSlot
	kvm.LocalDriveStageDir = localStage
	kvm.RunnerDrivePath = runnerImg
	kvm.ProcMounts = func() string { return procMounts }

	rep, code, err := RunCIExec(context.Background(), kvm, 2, 66001, "Imagine-27/compiler", sharedDir, filepath.Join(tmp, "slotwork"), "", "echo zero-spin", nil)
	if err != nil || code != 0 || !rep.TornDown {
		t.Fatalf("RunCIExec with virtiofs staging failed: code=%d err=%v rep=%+v", code, err, rep)
	}
	rawSlotHP, _ := os.ReadFile(hpSlot)
	if strings.TrimSpace(string(rawSlotHP)) != "0" {
		t.Fatalf("expected bootSlot to clamp halt_poll_ns=0, got %q", string(rawSlotHP))
	}
}

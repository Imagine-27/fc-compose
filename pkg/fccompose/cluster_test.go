package fccompose

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeProber struct {
	failOn string
	calls  []string
}

func (p *fakeProber) Probe(ctx context.Context, spec ServiceSpec) error {
	p.calls = append(p.calls, spec.Name)
	if p.failOn == spec.Name {
		return errors.New("unhealthy")
	}
	return nil
}

func TestClusterOrchestratorUpStatusDownAndRollback(t *testing.T) {
	kdir := makeFakeKernelDir(t)
	bdir := filepath.Join(t.TempDir(), "fc")
	cfg := Config{
		KernelDir:        kdir,
		BuildDir:         bdir,
		Arch:             ArchARM64,
		VCPU:             2,
		MemMiB:           512,
		GuestCID:         3,
		VsockPath:        filepath.Join(bdir, "v.sock"),
		PostgresDataMode: "persistent",
	}

	nextPID := 1000
	fr := &fakeRunner{
		paths:    map[string]string{"qemu-system-aarch64": "/bin/q"},
		startPID: 1001,
	}
	hpPath := filepath.Join(t.TempDir(), "cluster_halt_poll_ns")
	_ = os.WriteFile(hpPath, []byte("200000\n"), 0o644)
	rootfsFile := filepath.Join(t.TempDir(), "node.ext4")
	_ = os.WriteFile(rootfsFile, []byte("EXT4-CLUSTER"), 0o644)
	cfg.RootfsPath = rootfsFile

	// Wrap runner to issue unique PIDs per VM
	orch := &Orchestrator{Cfg: cfg, Runner: fr, GoOS: "darwin", HaltPollPath: hpPath}
	prober := &fakeProber{}
	cluster := &ClusterOrchestrator{
		Orch:         orch,
		Prober:       prober,
		ProbeTimeout: 500 * time.Millisecond,
		ProbeTick:    10 * time.Millisecond,
	}

	specs := []ServiceSpec{
		{ID: 0, Name: "microvm-kernel", Layer: 0, Port: 8443, URL: "http://127.0.0.1:8443/"},
		{ID: 1, Name: "postgres", Layer: 1, Port: 55432, URL: "postgres://127.0.0.1:55432"},
		{ID: 3, Name: "migrate", Layer: 2, Port: 0},
		{ID: 4, Name: "api", Layer: 3, Port: 3937, URL: "http://127.0.0.1:3937/"},
		{ID: 8, Name: "web-app", Layer: 4, Port: 8080, URL: "http://127.0.0.1:8080/"},
	}
	_ = nextPID

	st, err := cluster.ClusterUp(context.Background(), specs)
	if err != nil {
		t.Fatalf("ClusterUp failed: %v", err)
	}
	if len(st.Nodes) != 5 || !st.ZeroCloud || !st.KVMHaltPollZeroed {
		t.Fatalf("unexpected cluster state: %+v", st)
	}
	if st.Nodes[0].GuestIP != "172.16.0.10" || st.Nodes[0].TailTarget != "make fc-kernel-tail" {
		t.Fatalf("expected guest IP and tail target on cluster node: %+v", st.Nodes[0])
	}
	renderedMap := FormatServiceEndpointMap(BuildClusterEndpointRows(st))
	for _, want := range []string{
		"Firecracker MicroVM Service-to-Endpoint Map:",
		"http://127.0.0.1:8443/",
		"172.16.0.10:8443",
		"make fc-kernel-tail",
		"make fc-postgres-tail",
		"make fc-api-tail",
		"Tail Service   : make fc-<svc>-tail",
	} {
		if !strings.Contains(renderedMap, want) {
			t.Fatalf("FormatServiceEndpointMap missing %q:\n%s", want, renderedMap)
		}
	}
	previewMap := FormatServiceEndpointMap(BuildClusterEndpointRows(ClusterState{}))
	if !strings.Contains(previewMap, "state=stopped") || !strings.Contains(previewMap, "make fc-chain-node-tail") {
		t.Fatalf("expected default topology preview map when cluster stopped:\n%s", previewMap)
	}
	rtMap := FormatServiceEndpointMap(BuildRuntimeEndpointRows(RuntimeState{State: StateRunning, StateName: "running", PID: 1001}))
	if !strings.Contains(rtMap, "healthy=true") || !strings.Contains(rtMap, "make fc-web-app-tail") {
		t.Fatalf("unexpected runtime endpoint map:\n%s", rtMap)
	}
	if TailMakeTarget("gh-runner") != "make fc-runner-tail" || TailMakeTarget("") != "make fc-logs-tail" || LocalGuestEndpoint("", 0) != "172.16.0.10 (internal)" {
		t.Fatal("unexpected TailMakeTarget or LocalGuestEndpoint fallback")
	}
	// Verify strict topological boot order
	for i := 1; i < len(st.Nodes); i++ {
		if st.Nodes[i].Layer < st.Nodes[i-1].Layer || !st.Nodes[i].Healthy {
			t.Fatalf("invalid boot order or health at node %d: %+v", i, st.Nodes[i])
		}
	}

	// Status reports running
	live, err := cluster.ClusterStatus()
	if err != nil || len(live.Nodes) != 5 || live.Nodes[0].State != StateRunning {
		t.Fatalf("ClusterStatus failed: %+v err=%v", live, err)
	}

	// ClusterDown tears down in reverse DAG order (web-app first, microvm-kernel last)
	down, err := cluster.ClusterDown()
	if err != nil || len(down.Nodes) != 5 {
		t.Fatalf("ClusterDown failed: %+v err=%v", down, err)
	}
	if down.Nodes[0].Name != "web-app" || down.Nodes[len(down.Nodes)-1].Name != "microvm-kernel" {
		t.Fatalf("unexpected reverse teardown order: first=%s last=%s", down.Nodes[0].Name, down.Nodes[len(down.Nodes)-1].Name)
	}

	// Dead PID detection in ClusterStatus
	fr.alive = map[int]bool{}
	_ = cluster.saveClusterState(ClusterState{Nodes: []ClusterNodeState{{ID: 0, Name: "microvm-kernel", PID: 9999, State: StateRunning}}})
	rechecked, err := cluster.ClusterStatus()
	if err != nil || rechecked.Nodes[0].State != StateStopped || rechecked.Nodes[0].PID != 0 {
		t.Fatalf("dead PID cluster status failed: %+v err=%v", rechecked, err)
	}

	// Health probe failure triggers fail-closed rollback
	prober.failOn = "api"
	if _, err := cluster.ClusterUp(context.Background(), specs); err == nil {
		t.Fatal("expected ClusterUp health failure + rollback")
	}

	// StartDetached failure triggers rollback
	prober.failOn = ""
	fr.startErr = errors.New("start failed")
	if _, err := cluster.ClusterUp(context.Background(), specs); err == nil {
		t.Fatal("expected ClusterUp start failure")
	}

	// Invalid topology rejected immediately
	if _, err := cluster.ClusterUp(context.Background(), []ServiceSpec{{ID: 99, Name: "bad", Port: 8080}}); err == nil {
		t.Fatal("expected invalid topology error")
	}
}

func TestNetHealthProberAndInitWorkspace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p := NetHealthProber{}
	if err := p.Probe(context.Background(), ServiceSpec{Name: "worker", Port: 0}); err != nil {
		t.Fatalf("zero-port service should pass probe: %v", err)
	}
	if err := p.Probe(context.Background(), ServiceSpec{Name: "api", HealthURL: srv.URL + "/ok"}); err != nil {
		t.Fatalf("healthy HTTP probe failed: %v", err)
	}
	if err := p.Probe(context.Background(), ServiceSpec{Name: "api", HealthURL: srv.URL + "/fail"}); err == nil {
		t.Fatal("expected HTTP 503 probe failure")
	}
	if err := p.Probe(context.Background(), ServiceSpec{Name: "pg", Port: 1}); err == nil {
		t.Fatal("expected refused TCP port failure")
	}

	// InitWorkspace creates quickstart + Spotlight mute
	dir := t.TempDir()
	guide, err := InitWorkspace(dir)
	if err != nil {
		t.Fatalf("InitWorkspace failed: %v", err)
	}
	raw, err := os.ReadFile(guide)
	if err != nil || !strings.Contains(string(raw), "fc-compose v0.2 Quickstart") {
		t.Fatalf("unexpected quickstart guide: %q err=%v", string(raw), err)
	}
	if _, err := InitWorkspace(""); err == nil {
		t.Fatal("expected empty dir error")
	}
}

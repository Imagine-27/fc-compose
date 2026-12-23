package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Imagine-27/fc-compose/pkg/fccompose"
)

type memVsockConn struct {
	in  *bytes.Buffer
	out *bytes.Buffer
}

func (m *memVsockConn) Read(p []byte) (int, error)  { return m.in.Read(p) }
func (m *memVsockConn) Write(p []byte) (int, error) { return m.out.Write(p) }
func (m *memVsockConn) Close() error                { return nil }

func TestParseKernelCmdlineAndVsockHandler(t *testing.T) {
	siblingProbeTimeout = 20 * time.Millisecond
	cfg := parseKernelCmdline("console=ttyS0 fc.slot=3 fc.service=gh-runner fc.ip=172.16.3.21 fc.gw=172.16.3.1 fc.port=10443 fc.cid=159")
	if cfg.Slot != 3 || cfg.Service != "gh-runner" || cfg.IP != "172.16.3.21" || cfg.Port != 10443 || cfg.CID != 159 {
		t.Fatalf("unexpected parsed cmdline: %+v", cfg)
	}

	payload := fccompose.JITRunnerPayload{
		Slot:             3,
		JobID:            9901,
		Repo:             "Imagine-27/fc-compose",
		RunnerName:       "fc-graviton-s03-job-9901",
		Labels:           []string{"self-hosted", "fc-compose-ci"},
		EncodedJITConfig: "EPHEMERAL_VSOCK_RAM_ONLY_SMOKE_JIT_TOKEN",
		Ephemeral:        true,
	}
	raw, _ := json.Marshal(payload)
	conn := &memVsockConn{
		in:  bytes.NewBuffer(append(raw, '\n')),
		out: &bytes.Buffer{},
	}
	handleVsockJITConn(cfg, conn)
	if !strings.Contains(conn.out.String(), `"runner_name":"fc-graviton-s03-job-9901"`) {
		t.Fatalf("expected GuestJITExecutionProof JSON reply, got: %s", conn.out.String())
	}

	// Verify single-VM runner mode (fc.siblings=0) reports all_siblings_healthy=true without HTTP probes
	singleCfg := parseKernelCmdline("console=ttyS0 fc.slot=4 fc.service=gh-runner fc.ip=172.16.4.21 fc.gw=172.16.4.1 fc.port=0 fc.cid=175 fc.siblings=0")
	if singleCfg.Siblings != 0 {
		t.Fatalf("expected fc.siblings=0, got %d", singleCfg.Siblings)
	}
	conn2 := &memVsockConn{
		in:  bytes.NewBuffer(append(raw, '\n')),
		out: &bytes.Buffer{},
	}
	handleVsockJITConn(singleCfg, conn2)
	if !strings.Contains(conn2.out.String(), `"all_siblings_healthy":true`) || !strings.Contains(conn2.out.String(), `"single-vm-runner"`) {
		t.Fatalf("expected single-vm-runner healthy proof, got: %s", conn2.out.String())
	}

	// Error branches on empty/malformed vsock payload + helper lookups
	handleVsockJITConn(singleCfg, &memVsockConn{in: &bytes.Buffer{}, out: &bytes.Buffer{}})
	handleVsockJITConn(singleCfg, &memVsockConn{in: bytes.NewBufferString("{bad\n"), out: &bytes.Buffer{}})
	_ = tokenExistsOnDisk()
	_ = findPostgresBinDir()
}

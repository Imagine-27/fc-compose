package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jgrant27/fc-compose/pkg/fccompose"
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
		Repo:             "jgrant27/fc-compose",
		RunnerName:       "fc-graviton-s03-job-9901",
		Labels:           []string{"self-hosted", "fc-compose-ci"},
		EncodedJITConfig: "RAM_ONLY_JIT",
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
}

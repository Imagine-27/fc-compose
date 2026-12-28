package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestFailureCode(t *testing.T) {
	if got := failureCode(errors.New("no such image")); got != 1 {
		t.Errorf("a plain failure exits with %d, want 1", got)
	}
	if got := failureCode(fmt.Errorf("slot 1: %w", context.DeadlineExceeded)); got != 124 {
		t.Errorf("a job that ran out of time exits with %d, want 124", got)
	}
}

func makeFakeKernels(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	arm := make([]byte, 128)
	copy(arm[56:60], []byte{'A', 'R', 'M', 0x64})
	if err := os.WriteFile(filepath.Join(dir, "sgyal-os-arm64.Image"), arm, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCLI(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run(nil, &out, &errBuf); code != 2 {
		t.Fatalf("expected 2, got %d", code)
	}
	if code := run([]string{"unknown"}, &out, &errBuf); code != 2 {
		t.Fatalf("expected 2, got %d", code)
	}
	if code := run([]string{"plan", "-badflag"}, &out, &errBuf); code != 2 {
		t.Fatalf("expected 2, got %d", code)
	}
	out.Reset()
	if code := run([]string{"plan"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "Zero-YAML MicroVM Compose DAG") {
		t.Fatalf("plan failed (%d): %s %s", code, out.String(), errBuf.String())
	}
	out.Reset()
	if code := run([]string{"plan", "-json"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), `"microvm-kernel"`) {
		t.Fatalf("plan -json failed (%d): %s", code, out.String())
	}

	kdir := makeFakeKernels(t)
	bdir := filepath.Join(t.TempDir(), "fc")
	out.Reset()
	if code := run([]string{"prepare", "-kernel-dir", kdir, "-build-dir", bdir}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), `"zero_cloud": true`) {
		t.Fatalf("prepare failed (%d): %s", code, errBuf.String())
	}
	out.Reset()
	if code := run([]string{"status", "-kernel-dir", kdir, "-build-dir", bdir}, &out, &errBuf); code != 0 ||
		!strings.Contains(out.String(), "http://127.0.0.1:8080/") ||
		!strings.Contains(out.String(), "Firecracker MicroVM Service-to-Endpoint Map:") ||
		!strings.Contains(out.String(), "make fc-postgres-tail") ||
		!strings.Contains(out.String(), "Tail Service   : make fc-<svc>-tail") {
		t.Fatalf("status failed (%d): %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"status", "-json", "-kernel-dir", kdir, "-build-dir", bdir}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), `"stopped"`) {
		t.Fatalf("status -json failed (%d): %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"down", "-kernel-dir", kdir, "-build-dir", bdir}, &out, &errBuf); code != 0 {
		t.Fatalf("down failed (%d)", code)
	}
	out.Reset()
	if code := run([]string{"logs", "-kernel-dir", kdir, "-build-dir", bdir}, &out, &errBuf); code != 0 {
		t.Fatalf("logs failed (%d)", code)
	}
	out.Reset()
	if code := run([]string{"cluster-status", "-kernel-dir", kdir, "-build-dir", bdir}, &out, &errBuf); code != 0 ||
		!strings.Contains(out.String(), "Multi-MicroVM Cluster") ||
		!strings.Contains(out.String(), "Firecracker MicroVM Service-to-Endpoint Map:") ||
		!strings.Contains(out.String(), "172.16.0.10:8443") ||
		!strings.Contains(out.String(), "make fc-api-tail") {
		t.Fatalf("cluster-status failed (%d): %s %s", code, out.String(), errBuf.String())
	}
	out.Reset()
	if code := run([]string{"cluster-down", "-kernel-dir", kdir, "-build-dir", bdir}, &out, &errBuf); code != 0 {
		t.Fatalf("cluster-down failed (%d): %s", code, errBuf.String())
	}
	origWD, _ := os.Getwd()
	tmpWD := t.TempDir()
	_ = os.Chdir(tmpWD)
	out.Reset()
	codeInit := run([]string{"init"}, &out, &errBuf)
	_ = os.Chdir(origWD)
	if codeInit != 0 || !strings.Contains(out.String(), `"initialized"`) {
		t.Fatalf("init failed (%d): %s %s", codeInit, out.String(), errBuf.String())
	}
	if code := run([]string{"prepare", "-kernel-dir", t.TempDir(), "-build-dir", bdir}, &out, &errBuf); code != 1 {
		t.Fatalf("expected 1 on missing kernel, got %d", code)
	}

	// v0.4 CI subcommands: ci-plan, ci-cfn, ci-cutover, and ci-daemon validation
	out.Reset()
	if code := run([]string{"ci-plan", "-slot", "2", "-job-id", "4242", "-repo", "Imagine-27/compiler", "-build-dir", bdir}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "fcbr2") || !strings.Contains(out.String(), "gh-runner") {
		t.Fatalf("ci-plan failed (%d): %s %s", code, out.String(), errBuf.String())
	}
	out.Reset()
	if code := run([]string{"ci-plan", "-json", "-slot", "2", "-build-dir", bdir}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), `"172.16.2.0/24"`) {
		t.Fatalf("ci-plan -json failed (%d): %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"ci-plan", "-slot", "99"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-plan with slot 99 to exit 1, got %d", code)
	}
	out.Reset()
	if code := run([]string{"ci-cfn", "-instance-type", "c9g.metal-48xl"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), `"c9g.metal-48xl"`) {
		t.Fatalf("ci-cfn failed (%d): %s %s", code, out.String(), errBuf.String())
	}
	out.Reset()
	if code := run([]string{"ci-cfn", "-max-price-cents", "900", "-spend-cap-cents", "100"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-cfn exceeding spend cap to exit 1, got %d", code)
	}
	out.Reset()
	if code := run([]string{"ci-cutover"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), `"workstation-compiler,workstation-compiler-2"`) {
		t.Fatalf("ci-cutover failed (%d): %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"ci-fleet"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), `"zero-inbound-https-poller"`) {
		t.Fatalf("ci-fleet failed (%d): %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"ci-fleet", "-poll-once", "-github-token", ""}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-fleet -poll-once without token to exit 1, got %d", code)
	}
	out.Reset()
	if code := run([]string{"ci-fleet", "-poll-loops", "1", "-kernel-path", "/vmlinux", "-vcpu", "0", "-github-token", "t"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-fleet with invalid vcpu=0 to exit 1, got %d", code)
	}
	out.Reset()
	if code := run([]string{"ci-fleet", "-poll-loops", "2", "-github-token", "bad-offline-tok"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-fleet -poll-loops 2 with invalid token to exit 1, got %d", code)
	}
	out.Reset()
	if code := run([]string{"ci-fleet", "-poll-once", "-min-slot", "4", "-max-slots", "1", "-only-repos", "nonexistent/repo", "-kernel-path", "/bin/sh", "-github-token", "tok"}, &out, &errBuf); code != 0 {
		t.Fatalf("expected ci-fleet -only-repos nonexistent/repo (0 repos polled) to succeed cleanly, got %d (%s)", code, errBuf.String())
	}
	out.Reset()
	if code := run([]string{"ci-smoke", "-vcpu", "0"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-smoke with vcpu=0 to exit 1, got %d", code)
	}
	out.Reset()
	if code := run([]string{"ci-exec", "-vcpu", "0", "-cmd", "echo ok"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-exec with vcpu=0 to exit 1, got %d", code)
	}
	out.Reset()
	if code := run([]string{"ci-exec", "-kernel-path", "/bin/sh", "-scratch-mib", "128", "-cmd", "echo ok"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-exec with scratch-mib < 512 to exit 1, got %d", code)
	}
	out.Reset()
	if code := run([]string{"ci-exec", "-kernel-path", "/bin/sh", "-scratch-mib", "8192", "-cmd", ""}, &out, &errBuf); code == 0 {
		t.Fatal("expected ci-exec with empty -cmd to exit non-zero")
	}
	out.Reset()
	if code := run([]string{"ci-daemon", "-webhook-secret", ""}, &out, &errBuf); code != 1 {
		t.Fatalf("expected ci-daemon without webhook secret to exit 1, got %d", code)
	}
}

func TestCIExecNamedSiblingFlags(t *testing.T) {
	var out, errBuf bytes.Buffer
	// A malformed sibling list and a bad runner image name are refused before anything boots.
	if code := run([]string{"ci-exec", "-kernel-path", "/bin/sh", "-siblings", "postgres16", "-cmd", "echo ok"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected a malformed -siblings to exit 1, got %d", code)
	}
	if !strings.Contains(errBuf.String(), "name:port") {
		t.Fatalf("expected the sibling format in the error, got %q", errBuf.String())
	}
	errBuf.Reset()
	if code := run([]string{"ci-exec", "-kernel-path", "/bin/sh", "-runner-image", "../x", "-cmd", "echo ok"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected a bad -runner-image to exit 1, got %d", code)
	}
	// A jail that would run as root, or a jail user without a jailer, is refused.
	for _, bad := range [][]string{{"-jailer-bin", "/usr/local/bin/jailer"}, {"-jail-uid", "500001"}} {
		for _, sub := range []string{"ci-exec", "ci-smoke"} {
			errBuf.Reset()
			args := append([]string{sub, "-kernel-path", "/bin/sh", "-build-dir", t.TempDir(), "-cmd", "true"}, bad...)
			if code := run(args, &out, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "jail UID") {
				t.Fatalf("%s %v: code=%d %s", sub, bad, code, errBuf.String())
			}
		}
	}
	// A well-formed request reaches the engine and fails only because no golden image exists here.
	errBuf.Reset()
	if code := run([]string{"ci-exec", "-kernel-path", "/bin/sh", "-golden-dir", t.TempDir(), "-build-dir", t.TempDir(), "-siblings", "postgres16:5432,valkey8:6379", "-runner-image", "toolchain-go", "-cache-drive", "/dev/null", "-cmd", "echo ok"}, &out, &errBuf); code != 1 {
		t.Fatalf("expected missing golden images to exit 1, got %d (%s)", code, errBuf.String())
	}
}

func TestActionsJobInput(t *testing.T) {
	golden := t.TempDir()
	if err := os.WriteFile(filepath.Join(golden, "actions-runner.ext4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	drive, jit, err := actionsJob(golden, "actions-runner", "", strings.NewReader(" TOKEN\n"))
	if err != nil || jit != "TOKEN" || filepath.Base(drive) != "actions-runner.ext4" {
		t.Fatalf("actionsJob = %q %q %v", drive, jit, err)
	}
	if d, jit, err := actionsJob(golden, "actions-runner", "true", strings.NewReader("TOKEN")); err != nil || jit != "" || d != drive {
		t.Fatalf("with -cmd only the drive is used: %q %q %v", d, jit, err)
	}
	for _, name := range []string{"../actions-runner", "missing"} {
		if _, _, err := actionsJob(golden, name, "", strings.NewReader("TOKEN")); err == nil {
			t.Errorf("name=%q must be refused", name)
		}
	}
	if _, _, err := actionsJob(golden, "actions-runner", "", iotest.ErrReader(io.ErrUnexpectedEOF)); err == nil {
		t.Error("an unreadable JIT config must be refused")
	}

	old := stdin
	defer func() { stdin = old }()
	stdin = strings.NewReader("")
	var out, errBuf bytes.Buffer
	base := []string{"ci-exec", "-kernel-path", "/bin/sh", "-golden-dir", golden, "-build-dir", t.TempDir(), "-timeout", "5s"}
	if code := run(append(base, "-actions-runner", "actions-runner"), &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "JIT config") {
		t.Fatalf("an empty JIT config must be refused: code=%d %s", code, errBuf.String())
	}
	errBuf.Reset()
	if code := run(append(base, "-cmd", "true", "-deny-tcp", "70000"), &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "invalid TCP port") {
		t.Fatalf("an invalid port must be refused: code=%d %s", code, errBuf.String())
	}
}

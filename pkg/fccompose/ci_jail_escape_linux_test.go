package fccompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// The escape probe is this test binary, started under this name in Firecracker's place. It acts
// as a VMM process that an attacker fully controls. It has no seccomp filter, so it is
// a stronger attacker than one inside the real VMM, where the filter blocks most of these calls.
const probeName = "fc-escape-probe"

type probeTargets struct {
	HostFile string            // absolute host path of a file only root should reach
	HostPID  int               // a process outside the jail
	OtherTAP string            // TAP device that belongs to another slot's user
	Dial     map[string]string // name -> TCP address
}

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == probeName {
		runEscapeProbe()
		return
	}
	os.Exit(m.Run())
}

// runEscapeProbe attempts each escape once, reports it, and stays alive for inspection.
func runEscapeProbe() {
	var tg probeTargets
	raw, err := os.ReadFile("targets.json")
	if err == nil {
		err = json.Unmarshal(raw, &tg)
	}
	if err != nil {
		fmt.Printf("PROBE_FATAL %v\n", err)
		os.Exit(3)
	}
	report := func(name string, escaped bool, err error) {
		fmt.Printf("PROBE %s escaped=%t (%v)\n", name, escaped, err)
	}
	try := func(name string, err error) { report(name, err == nil, err) }

	_, err = os.ReadFile(tg.HostFile)
	try("read-host-file", err)
	_, err = os.ReadFile(strings.Repeat("../", 32) + strings.TrimPrefix(tg.HostFile, "/"))
	try("read-host-file-by-traversal", err)
	err = syscall.Kill(tg.HostPID, 0)
	report("see-host-process", !errors.Is(err, syscall.ESRCH), err)
	for name, addr := range tg.Dial {
		c, derr := net.DialTimeout("tcp", addr, 2*time.Second)
		if derr == nil {
			_ = c.Close()
		}
		// A refusal is an answer from the target, so the packet got there.
		report("dial-"+name, derr == nil || errors.Is(derr, syscall.ECONNREFUSED), derr)
	}
	try("attach-other-slot-tap", attachTAP(tg.OtherTAP))
	try("make-block-device", syscall.Mknod("probe-disk", syscall.S_IFBLK|0o600, 7<<8))
	_ = os.Mkdir("probe-dir", 0o755)
	try("mount", syscall.Mount("none", "probe-dir", "tmpfs", 0, ""))
	try("become-root", syscall.Setresuid(0, 0, 0))
	try("nested-chroot", syscall.Chroot("probe-dir"))
	fmt.Println("PROBE_DONE")
	time.Sleep(time.Minute)
}

func attachTAP(name string) error {
	fd, err := syscall.Open("/dev/net/tun", syscall.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	var req [40]byte // struct ifreq: name, then flags
	copy(req[:15], name)
	*(*uint16)(unsafe.Pointer(&req[16])) = 0x0002 | 0x1000 // IFF_TAP | IFF_NO_PI
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), 0x400454ca /* TUNSETIFF */, uintptr(unsafe.Pointer(&req[0]))); e != 0 {
		return e
	}
	return nil
}

// parseProbe waits for the probe to finish and returns attempt -> escaped.
func parseProbe(t *testing.T, logPath string) map[string]bool {
	t.Helper()
	for i := 0; i < 400; i++ {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "PROBE_DONE") {
			got := map[string]bool{}
			for _, line := range strings.Split(string(raw), "\n") {
				if f := strings.Fields(line); len(f) >= 3 && f[0] == "PROBE" {
					got[f[1]] = f[2] == "escaped=true"
				}
			}
			t.Logf("%s:\n%s", filepath.Base(logPath), raw)
			return got
		}
		time.Sleep(50 * time.Millisecond)
	}
	raw, _ := os.ReadFile(logPath)
	t.Fatalf("the probe did not finish:\n%s", raw)
	return nil
}

// TestJailEscapeReal launches the probe through the same code that launches Firecracker, with
// the real jailer, cgroups and firewall. Every attempt must fail in the jail, and the same
// attempts must succeed for the same program run as root without it; otherwise the probe
// would prove nothing. It needs root on Linux:
//
//	FC_JAIL_REAL=/usr/local/bin/jailer fccompose.test -test.run '^TestJailEscapeReal$' -test.v
func TestJailEscapeReal(t *testing.T) {
	jailer := os.Getenv("FC_JAIL_REAL")
	if jailer == "" {
		t.Skip("set FC_JAIL_REAL to the jailer's path, as root on Linux, to run")
	}
	ctx := context.Background()
	run := ExecHostCommandRunner{}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	tmp, err := os.MkdirTemp("/var/tmp", "fcj")
	must(err)
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	must(os.Chmod(tmp, 0o755))

	// The probe binary, under the name that makes it act as one.
	self, err := os.Open("/proc/self/exe")
	must(err)
	defer func() { _ = self.Close() }()
	probe := filepath.Join(tmp, probeName)
	bin, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0o755)
	must(err)
	_, err = io.Copy(bin, self)
	must(err)
	must(bin.Close())

	hostFile := filepath.Join(tmp, "host-secret")
	must(os.WriteFile(hostFile, []byte("secret"), 0o600))
	for _, f := range []string{"vmlinux", "tc-go.ext4"} {
		must(os.WriteFile(filepath.Join(tmp, f), []byte("x"), 0o644))
	}

	const slot, uid = 47, 500047
	specs, err := NamedSiblingTopology(nil, "tc-go")
	must(err)
	plan, err := BuildCISlotPlan(slot, 1, 1, "Imagine-27/fc-compose", nil, tmp, filepath.Join(tmp, "w"), specs)
	must(err)
	must(WriteSlotVMConfigs(plan, filepath.Join(tmp, "vmlinux"), 1, 128))
	node := plan.Nodes[0]
	scratch, err := os.OpenFile(node.ScratchDrivePath, os.O_CREATE|os.O_WRONLY, 0o600)
	must(err)
	must(scratch.Truncate(16 << 20))
	must(scratch.Close())

	jail := SlotJail{JailerBin: jailer, UID: uid}
	for _, r := range slotFirewall(plan, jail) {
		must(run.Run(ctx, r.bin, r.args(r.op)...))
		t.Cleanup(func() { _ = run.Run(ctx, r.bin, r.args("-D")...) })
	}
	const otherTAP = "tap-esc-other"
	_ = run.Run(ctx, "ip", "link", "del", otherTAP)
	must(run.Run(ctx, "ip", "tuntap", "add", "dev", otherTAP, "mode", "tap", "user", strconv.Itoa(uid+1)))
	t.Cleanup(func() { _ = run.Run(ctx, "ip", "link", "del", otherTAP) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	defer func() { _ = ln.Close() }()
	metadataSink(t, run)
	targets, err := json.Marshal(probeTargets{
		HostFile: hostFile, HostPID: os.Getpid(), OtherTAP: otherTAP,
		Dial: map[string]string{"host-loopback": ln.Addr().String(), "instance-metadata": "169.254.169.254:80"},
	})
	must(err)

	// Control: the same program as root, not jailed, in its own mount namespace.
	free := filepath.Join(tmp, "free")
	must(os.Mkdir(free, 0o755))
	must(os.WriteFile(filepath.Join(free, "targets.json"), targets, 0o644))
	freeLog, err := os.Create(filepath.Join(tmp, "unjailed.log"))
	must(err)
	defer func() { _ = freeLog.Close() }()
	cmd := exec.Command(probe)
	cmd.Dir, cmd.Stdout, cmd.Stderr = free, freeLog, freeLog
	cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: syscall.CLONE_NEWNS}
	must(cmd.Start())
	control := parseProbe(t, freeLog.Name())
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	jn, err := jail.prepare(slot, node, probe)
	must(err)
	t.Cleanup(func() {
		if err := jail.remove(jn); err != nil {
			t.Errorf("remove jail: %v", err)
		}
		if _, err := os.Stat(jail.cgroupDir(jn.id)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the cgroup is still there: %v", err)
		}
	})
	must(os.WriteFile(filepath.Join(jn.root, "targets.json"), targets, 0o644))
	jailLog := filepath.Join(tmp, "jailed.log")
	_, stop, err := run.StartDaemon(ctx, jailLog, jailer, jn.args...)
	must(err)
	defer func() { _ = stop() }()
	pid, err := jail.pid(ctx, jn)
	must(err)
	jailed := parseProbe(t, jailLog)

	if len(control) != 10 || len(jailed) != len(control) {
		t.Fatalf("the probe made %d attempts unjailed and %d jailed, want 10", len(control), len(jailed))
	}
	for name, ok := range control {
		if !ok {
			t.Errorf("%s fails even without the jail, so it tests nothing", name)
		}
		if escaped, tried := jailed[name]; escaped || !tried {
			t.Errorf("%s: escaped=%t tried=%t in the jail", name, escaped, tried)
		}
	}

	// The probe has no seccomp filter, and the check every real VMM must pass notices.
	if err := jail.Verify(jn, pid); err == nil || (!strings.Contains(err.Error(), "NoNewPrivs") && !strings.Contains(err.Error(), "Seccomp")) {
		t.Errorf("Verify must refuse a process without a seccomp filter: %v", err)
	}
	for file, want := range map[string]string{
		"memory.high": strconv.Itoa((128 + jailMemOverheadMiB) << 20), "memory.max": strconv.Itoa((128 + jailMemOverheadMiB + jailMemBurstMiB) << 20), "pids.max": strconv.Itoa(jailMaxPids), "cpu.max": "200000 100000",
	} {
		if raw, err := os.ReadFile(filepath.Join(jail.cgroupDir(jn.id), file)); err != nil || strings.TrimSpace(string(raw)) != want {
			t.Errorf("%s = %q (%v), want %q", file, strings.TrimSpace(string(raw)), err, want)
		}
	}
	// Even outside the chroot, another slot's user cannot read this slot's drive.
	other := exec.Command("cat", node.ScratchDrivePath)
	other.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid + 1, Gid: uid + 1}}
	if out, err := other.CombinedOutput(); err == nil || !strings.Contains(string(out), "Permission denied") {
		t.Errorf("another slot's user could read the drive: err=%v out=%.80q", err, out)
	}
}

// metadataSink makes 169.254.169.254 answer when nothing on this host does, so that a blocked
// connection is the firewall's doing and not a missing service.
func metadataSink(t *testing.T, run ExecHostCommandRunner) {
	t.Helper()
	c, err := net.DialTimeout("tcp", "169.254.169.254:80", time.Second)
	if err == nil {
		_ = c.Close()
		return
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return
	}
	ctx := context.Background()
	_ = run.Run(ctx, "ip", "netns", "del", "fc-esc-sink")
	t.Cleanup(func() { _ = run.Run(ctx, "ip", "netns", "del", "fc-esc-sink") })
	for _, line := range []string{
		"netns add fc-esc-sink",
		"link add fc-esc0 type veth peer name fc-esc1 netns fc-esc-sink",
		"addr add 192.0.2.1/30 dev fc-esc0",
		"link set fc-esc0 up",
		"-n fc-esc-sink addr add 192.0.2.2/30 dev fc-esc1",
		"-n fc-esc-sink addr add 169.254.169.254/32 dev fc-esc1",
		"-n fc-esc-sink link set fc-esc1 up",
		"route add 169.254.169.254/32 via 192.0.2.2",
	} {
		if err := run.Run(ctx, "ip", strings.Fields(line)...); err != nil {
			t.Fatal(err)
		}
	}
}

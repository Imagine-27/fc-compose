package fccompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testJailUID = 500004

const goodStatus = "Name:\tfc_vcpu 0\nUid:\t500004\t500004\t500004\t500004\nGid:\t500004\t500004\t500004\t500004\nGroups:\t \n" +
	"CapInh:\t0000000000000000\nCapPrm:\t0000000000000000\nCapEff:\t0000000000000000\nCapAmb:\t0000000000000000\nNoNewPrivs:\t1\nSeccomp:\t2\n"

// fakeProcess writes a /proc entry for a VMM that is correctly jailed in root.
func fakeProcess(t *testing.T, proc string, pid int, root, id string) string {
	t.Helper()
	dir := filepath.Join(proc, fmt.Sprint(pid))
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"ns", "task/" + fmt.Sprint(pid), "task/" + fmt.Sprint(pid+1)} {
		must(os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	must(os.MkdirAll(filepath.Join(proc, "self", "ns"), 0o755))
	must(os.Symlink(root, filepath.Join(dir, "root")))
	for _, ns := range []string{"mnt", "pid"} {
		must(os.Symlink(ns+":[9]", filepath.Join(dir, "ns", ns)))
		if _, err := os.Lstat(filepath.Join(proc, "self", "ns", ns)); err != nil {
			must(os.Symlink(ns+":[1]", filepath.Join(proc, "self", "ns", ns)))
		}
	}
	must(os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::/fc-slots/"+id+"\n"), 0o644))
	for _, tid := range []int{pid, pid + 1} {
		must(os.WriteFile(filepath.Join(dir, "task", fmt.Sprint(tid), "status"), []byte(goodStatus), 0o644))
	}
	return dir
}

func TestJailVerifyRefusesEveryMissingPart(t *testing.T) {
	status := func(old, new string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			// Only the second thread is wrong: every thread is checked, not just the first.
			if !strings.Contains(goodStatus, old) {
				t.Fatalf("fixture has no %q", old)
			}
			if err := os.WriteFile(filepath.Join(dir, "task", "701", "status"), []byte(strings.Replace(goodStatus, old, new, 1)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	replaceLink := func(rel, target string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, rel))
			if err := os.Symlink(target, filepath.Join(dir, rel)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		breakIt func(*testing.T, string)
		want    string
	}{
		"nothing missing":      {nil, ""},
		"runs as root":         {status("Uid:\t500004\t500004", "Uid:\t0\t0"), "Uid"},
		"saved uid is root":    {status("500004\nGid", "0\nGid"), "Uid"},
		"another slot's gid":   {status("Gid:\t500004", "Gid:\t500005"), "Gid"},
		"kvm group kept":       {status("Groups:\t ", "Groups:\t104 "), "Groups"},
		"effective capability": {status("CapEff:\t0000000000000000", "CapEff:\t0000000000200000"), "CapEff"},
		"permitted capability": {status("CapPrm:\t0000000000000000", "CapPrm:\t0000000000200000"), "CapPrm"},
		"seccomp off":          {status("Seccomp:\t2", "Seccomp:\t0"), "Seccomp"},
		"seccomp not reported": {status("Seccomp:\t2\n", ""), "Seccomp"},
		"can gain privileges":  {status("NoNewPrivs:\t1", "NoNewPrivs:\t0"), "NoNewPrivs"},
		"host root directory":  {replaceLink("root", "/"), "process root"},
		"host mount namespace": {replaceLink("ns/mnt", "mnt:[1]"), "mnt namespace"},
		"host pid namespace":   {replaceLink("ns/pid", "pid:[1]"), "pid namespace"},
		"outside its cgroup": {func(t *testing.T, dir string) {
			_ = os.WriteFile(filepath.Join(dir, "cgroup"), []byte("0::/user.slice\n"), 0o644)
		}, "cgroup"},
		"process gone": {func(t *testing.T, dir string) { _ = os.RemoveAll(dir) }, "process root"},
		"no threads":   {func(t *testing.T, dir string) { _ = os.RemoveAll(filepath.Join(dir, "task")) }, "no threads"},
		"thread unreadable": {func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, "task", "701", "status"))
		}, "thread 701"},
	} {
		t.Run(name, func(t *testing.T) {
			proc, root := t.TempDir(), t.TempDir()
			dir := fakeProcess(t, proc, 700, root, "s04-11")
			if tc.breakIt != nil {
				tc.breakIt(t, dir)
			}
			j := SlotJail{JailerBin: "/jailer", UID: testJailUID, procRoot: proc}
			err := j.Verify(jailedNode{id: "s04-11", root: root}, 700)
			if tc.want == "" && err != nil {
				t.Fatalf("a correct jail was refused: %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}
	j := SlotJail{JailerBin: "/jailer", UID: testJailUID}
	if err := j.Verify(jailedNode{id: "x", root: filepath.Join(t.TempDir(), "gone")}, 1); err == nil {
		t.Fatal("a missing chroot must be refused")
	}
}

func TestSlotJailValidate(t *testing.T) {
	for _, tc := range []struct {
		jail SlotJail
		ok   bool
	}{
		{SlotJail{}, true},
		{SlotJail{UID: 500001}, false},
		{SlotJail{JailerBin: "/usr/local/bin/jailer", UID: 500001}, true},
		{SlotJail{JailerBin: "jailer", UID: 500001}, false},
		{SlotJail{JailerBin: "/usr/local/bin/jailer"}, false},
		{SlotJail{JailerBin: "/usr/local/bin/jailer", UID: 999}, false},
		{SlotJail{JailerBin: "/usr/local/bin/jailer", UID: 65534}, false},
		{SlotJail{JailerBin: "/usr/local/bin/jailer", UID: 1 << 31}, false},
	} {
		if err := tc.jail.Validate(); (err == nil) != tc.ok {
			t.Errorf("Validate(%+v) = %v, want ok=%t", tc.jail, err, tc.ok)
		}
	}
}

// jailFakeRunner stands in for the jailer: it writes the PID file and a /proc entry, then lets
// fakeHostCmdRunner answer as the guest.
type jailFakeRunner struct {
	fakeHostCmdRunner
	t        *testing.T
	proc     string
	cgroup   string
	nextPID  int
	status   string
	noPID    bool
	exports  bool
	failRule string
	cfgs     map[string]FirecrackerSlotVMConfig
	args     map[string][]string
}

func (f *jailFakeRunner) Run(ctx context.Context, name string, args ...string) error {
	_ = f.fakeHostCmdRunner.Run(ctx, name, args...)
	if name == "setpriv" && f.exports {
		staging := filepath.Join(filepath.Dir(args[len(args)-1]), "export-staging")
		if err := os.Mkdir(filepath.Join(staging, "export"), 0o755); err != nil {
			f.t.Error(err)
		}
	}
	if line := name + " " + strings.Join(args, " "); f.failRule != "" && strings.HasPrefix(line, f.failRule) {
		return errors.New("rule refused")
	}
	return nil
}

func (f *jailFakeRunner) StartDaemon(ctx context.Context, logPath, name string, args ...string) (int, func() error, error) {
	if name != "/usr/local/bin/jailer" {
		f.t.Errorf("a VMM was started without the jailer: %s", name)
	}
	flag := func(key string) string {
		for i, a := range args[:len(args)-1] {
			if a == key {
				return args[i+1]
			}
		}
		return ""
	}
	id := flag("--id")
	root := filepath.Join(flag("--chroot-base-dir"), filepath.Base(flag("--exec-file")), id, "root")
	raw, err := os.ReadFile(filepath.Join(root, "vm.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	var cfg FirecrackerSlotVMConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		f.t.Fatal(err)
	}
	f.cfgs[id], f.args[id] = cfg, args
	if f.noPID {
		return 1, func() error { return nil }, nil
	}
	f.nextPID += 10
	fakeProcess(f.t, f.proc, f.nextPID, root, id)
	if f.status != "" {
		_ = os.WriteFile(filepath.Join(f.proc, fmt.Sprint(f.nextPID), "task", fmt.Sprint(f.nextPID), "status"), []byte(f.status), 0o644)
	}
	_ = os.WriteFile(filepath.Join(root, "firecracker.pid"), []byte(fmt.Sprint(f.nextPID)), 0o644)
	_ = os.MkdirAll(filepath.Join(f.cgroup, jailParentCgroup, id), 0o755)

	// The guest side listens on the socket's host path.
	cfg.Vsock.UDSPath = filepath.Join(root, "v.sock")
	raw, _ = json.Marshal(cfg)
	hostCfg := filepath.Join(f.t.TempDir(), "vm.json")
	_ = os.WriteFile(hostCfg, raw, 0o644)
	return f.fakeHostCmdRunner.StartDaemon(ctx, logPath, name, hostCfg)
}

func TestJailedSlotBoot(t *testing.T) {
	// A short path: the vsock socket lives inside the jail and its host path is limited.
	tmp, err := os.MkdirTemp("/tmp", "fcj")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	golden, work := filepath.Join(tmp, "golden"), filepath.Join(tmp, "w")
	_ = os.MkdirAll(golden, 0o755)
	for _, p := range []string{"golden/valkey8.ext4", "golden/tc-go.ext4", "vmlinux", "firecracker", "cache.img"} {
		if err := os.WriteFile(filepath.Join(tmp, p), []byte("data "+p), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sibs, _ := ParseSiblings("valkey8:6379:128")
	specs, _ := NamedSiblingTopology(sibs, "tc-go")
	newBackend := func() (*KVMFirecrackerSlotBackend, *jailFakeRunner, map[string]int) {
		r := &jailFakeRunner{t: t, proc: filepath.Join(t.TempDir(), "proc"), cgroup: t.TempDir(), cfgs: map[string]FirecrackerSlotVMConfig{}, args: map[string][]string{}}
		owned := map[string]int{}
		b, err := NewKVMFirecrackerSlotBackend(filepath.Join(tmp, "firecracker"), filepath.Join(tmp, "vmlinux"), 2, 2048)
		if err != nil {
			t.Fatal(err)
		}
		b.Runner, b.Prober, b.ScratchSizeMiB = r, alwaysHealthyProber{}, 1
		b.ReadyTimeout, b.PollInterval = 2*time.Second, 5*time.Millisecond
		b.CacheDrivePath = filepath.Join(tmp, "cache.img")
		b.Jail = SlotJail{JailerBin: "/usr/local/bin/jailer", UID: testJailUID, procRoot: r.proc, cgroupRoot: r.cgroup, pidWait: 50 * time.Millisecond,
			chown: func(p string, uid, gid int) error { owned[filepath.Base(p)] = uid; return nil }}
		return b, r, owned
	}
	boot := func(b *KVMFirecrackerSlotBackend, out *strings.Builder) error {
		_, code, err := RunCIExecTopology(context.Background(), b, 4, 88001, "Imagine-27/fc-cloud", golden, work, "", "echo ok", specs, out)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit code %d", code)
		}
		return err
	}

	b, r, owned := newBackend()
	var out strings.Builder
	if err := boot(b, &out); err != nil {
		t.Fatalf("jailed boot: %v\n%s", err, out.String())
	}
	// Inside the jail every path is a fixed name; nothing names a host path.
	runner := r.cfgs["s04-11"]
	if runner.BootSource.KernelImagePath != "/vmlinux" || runner.Vsock.UDSPath != "/v.sock" || len(runner.Drives) != 3 {
		t.Fatalf("runner's jailed config: %+v", runner)
	}
	for i, want := range []string{"/rootfs", "/scratch", "/cache"} {
		if runner.Drives[i].PathOnHost != want {
			t.Fatalf("drive %d is %q, want %q", i, runner.Drives[i].PathOnHost, want)
		}
	}
	if owned["scratch"] != testJailUID || owned["cache"] != testJailUID || owned["rootfs"] != 0 || owned["vmlinux"] != 0 {
		t.Fatalf("only writable drives belong to the jailed user: %v", owned)
	}
	args := strings.Join(r.args["s04-11"], " ")
	for _, want := range []string{
		"--uid 500004 --gid 500004", "--new-pid-ns", "--cgroup-version 2 --parent-cgroup fc-slots",
		fmt.Sprintf("memory.high=%d", int64(2048+jailMemOverheadMiB)<<20), fmt.Sprintf("memory.max=%d", int64(2048+jailMemOverheadMiB+jailMemBurstMiB)<<20), "pids.max=128", "cpu.max=300000 100000",
		"fsize=1048576", "-- --no-api --config-file /vm.json",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("jailer arguments are missing %q:\n%s", want, args)
		}
	}
	if strings.Contains(args, "seccomp") {
		t.Errorf("nothing may change Firecracker's default seccomp filters: %s", args)
	}
	if n := strings.Count(out.String(), "FC_JAIL_VERIFIED "); n != 2 {
		t.Errorf("%d microVMs reported as verified, want 2:\n%s", n, out.String())
	}
	cmds := strings.Join(r.cmds, "\n")
	for _, want := range []string{
		"ip tuntap add dev tap-s4v11 mode tap user 500004",
		"iptables -I FORWARD -i fcbr4 -d 169.254.0.0/16 -j DROP",
		"iptables -I INPUT -i fcbr4 -j DROP",
		"ip6tables -I FORWARD -i fcbr4 -j DROP",
		"iptables -I OUTPUT -m owner --uid-owner 500004 -j DROP",
		"iptables -D OUTPUT -m owner --uid-owner 500004 -j DROP",
	} {
		if !strings.Contains(cmds, want) {
			t.Errorf("missing command %q", want)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(work, "jail", "firecracker", "*")); len(left) != 0 {
		t.Errorf("jails left behind: %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(r.cgroup, jailParentCgroup, "*")); len(left) != 2 {
		// The fake cgroup directories hold a cgroup.kill file, so rmdir cannot remove them.
		t.Errorf("cgroups: %v", left)
	} else if raw, _ := os.ReadFile(filepath.Join(left[0], "cgroup.kill")); string(raw) != "1" {
		t.Errorf("the cgroup was not killed: %q", raw)
	}
	if !strings.Contains(out.String(), "FC_TEARDOWN_INCOMPLETE slot=4") {
		t.Errorf("a cgroup that could not be removed must be reported:\n%s", out.String())
	}

	// A VMM without its seccomp filter never receives the job's token.
	b, r, _ = newBackend()
	r.status = strings.Replace(goodStatus, "Seccomp:\t2", "Seccomp:\t0", 1)
	if err := boot(b, &out); err == nil || !strings.Contains(err.Error(), "Seccomp") {
		t.Fatalf("an unfiltered VMM must stop the job: %v", err)
	}
	if _, ok := b.LastProof(4); ok {
		t.Fatal("the token was delivered to an unverified slot")
	}

	// Every blocking rule is required; the slot does not boot without it.
	plan, _ := BuildCISlotPlan(4, 1, 1, "Imagine-27/fc-cloud", nil, golden, work, specs)
	for _, rule := range slotFirewall(plan, b.Jail) {
		b, r, _ = newBackend()
		r.failRule = rule.bin + " " + strings.Join(rule.args(rule.op), " ")
		err := boot(b, &out)
		if rule.blocks() && (err == nil || len(r.cfgs) != 0) {
			t.Errorf("the slot booted although %q failed: err=%v", r.failRule, err)
		}
		if !rule.blocks() && err != nil {
			t.Errorf("%q: %v", r.failRule, err)
		}
	}

	// The job's exported files are read by an unprivileged process, never through a host mount.
	b, r, _ = newBackend()
	b.ExportDir = filepath.Join(tmp, "out")
	r.exports = true
	if err := boot(b, &out); err != nil {
		t.Fatal(err)
	}
	cmds = strings.Join(r.cmds, "\n")
	if !strings.Contains(cmds, "setpriv --reuid 500004 --regid 500004 --clear-groups --no-new-privs debugfs -R rdump /export ") ||
		!strings.Contains(cmds, "/export-staging/export/. "+b.ExportDir+"/") || strings.Contains(cmds, "\nmount ") {
		t.Fatalf("export commands:\n%s", cmds)
	}
	for _, step := range []string{"setpriv ", "cp -a "} {
		b, r, _ = newBackend()
		b.ExportDir, r.exports, r.failRule = filepath.Join(tmp, "out"), true, step
		out.Reset()
		if err := boot(b, &out); err != nil || !strings.Contains(out.String(), "the job's exported files") {
			t.Errorf("a failed %q must be reported: err=%v\n%s", step, err, out.String())
		}
	}

	b, r, _ = newBackend()
	r.noPID = true
	if err := boot(b, &out); err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Fatalf("a jailer that starts nothing must fail the job: %v", err)
	}
	b, _, _ = newBackend()
	b.Jail.UID = 0
	if err := boot(b, &out); err == nil {
		t.Fatal("a jail as root must be refused")
	}
	b, _, _ = newBackend()
	long := filepath.Join(tmp, strings.Repeat("d", 90))
	if _, _, err := RunCIExecTopology(context.Background(), b, 4, 1, "Imagine-27/fc-cloud", golden, long, "", "true", specs, nil); err == nil || !strings.Contains(err.Error(), "shorter build directory") {
		t.Fatalf("a socket path that cannot be bound must be refused: %v", err)
	}
	b, _, _ = newBackend()
	b.FirecrackerBin = filepath.Join(tmp, "missing")
	if err := boot(b, &out); err == nil {
		t.Fatal("a missing firecracker binary must fail")
	}
}

func TestJailFilePlacement(t *testing.T) {
	dir := t.TempDir()
	j := SlotJail{JailerBin: "/jailer", UID: testJailUID, chown: func(string, int, int) error { return nil }}
	src := filepath.Join(dir, "src")
	_ = os.WriteFile(src, []byte("image"), 0o644)
	same := func(a, b string) bool {
		x, _ := os.Stat(a)
		y, _ := os.Stat(b)
		return x != nil && y != nil && os.SameFile(x, y)
	}
	if err := j.placeReadOnly(src, filepath.Join(dir, "a")); err != nil || !same(src, filepath.Join(dir, "a")) {
		t.Fatalf("a world-readable image is hard-linked: %v", err)
	}
	// A file the jailed user cannot read, or that anyone can write, is copied read-only: the
	// jailed user never gets a writable link to a shared image.
	for i, mode := range []os.FileMode{0o600, 0o666} {
		_ = os.Chmod(src, mode)
		dst := filepath.Join(dir, fmt.Sprintf("copy%d", i))
		if err := j.placeReadOnly(src, dst); err != nil || same(src, dst) {
			t.Fatalf("mode %o must be copied: %v", mode, err)
		}
		if st, _ := os.Stat(dst); st.Mode().Perm() != 0o444 {
			t.Fatalf("copy mode is %o", st.Mode().Perm())
		}
		if err := j.placeReadOnly(src, dst); err == nil {
			t.Fatal("an existing destination must be refused")
		}
	}
	if err := j.placeReadOnly(filepath.Join(dir, "none"), filepath.Join(dir, "x")); err == nil {
		t.Fatal("a missing image must fail")
	}
	if err := j.placeWritable(filepath.Join(dir, "none"), filepath.Join(dir, "x")); err == nil {
		t.Fatal("a missing drive must fail")
	}
	if err := j.placeWritable("/dev/null", filepath.Join(dir, "null")); err == nil {
		t.Fatal("a character device is not a drive")
	}
	if err := j.placeWritable(src, filepath.Join(dir, "no", "such", "dir")); err == nil {
		t.Fatal("a drive that cannot be linked must fail")
	}
	j.chown = nil
	if os.Geteuid() != 0 {
		if err := j.placeWritable(src, filepath.Join(dir, "own")); err == nil {
			t.Fatal("a failed ownership change must fail")
		}
	}
}

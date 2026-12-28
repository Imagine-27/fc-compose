package fccompose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	// jailParentCgroup holds one child cgroup per jailed microVM.
	jailParentCgroup = "fc-slots"
	// jailMemOverheadMiB is what a VMM may use beyond its guest's memory (page cache is reclaimed).
	jailMemOverheadMiB = 256
	// jailMemBurstMiB is how far past that a VMM may go before the host ends it. Between the two
	// the kernel slows it and takes its page cache back. Without the gap a build that filled its
	// memory while the host's disk was slow had pages that could not be written out in time, and
	// its microVM was ended instead of slowed (#23).
	jailMemBurstMiB = 512
	// jailMaxPids bounds threads per VMM: one VMM thread, its workers and one thread per vCPU.
	jailMaxPids = 128
	// maxUnixSocketPath is the longest host path a vsock socket may have (sun_path is 108 bytes).
	maxUnixSocketPath = 107
)

// SlotJail runs every microVM of a slot under Firecracker's jailer: its own chroot, mount and
// PID namespaces, an unprivileged UID/GID, and a cgroup with memory, CPU and thread limits.
// Firecracker's default seccomp filters stay on. A zero JailerBin means no jail.
type SlotJail struct {
	JailerBin string
	// UID is the unprivileged user and group ID of every VMM in the slot. Callers that run
	// several slots give each slot its own.
	UID int64

	procRoot   string // "" = /proc
	cgroupRoot string // "" = /sys/fs/cgroup
	chown      func(path string, uid, gid int) error
	pidWait    time.Duration
}

// Enabled reports whether microVMs are jailed.
func (j SlotJail) Enabled() bool { return strings.TrimSpace(j.JailerBin) != "" }

// Validate refuses a jail that would run the VMM as root or as a system user.
func (j SlotJail) Validate() error {
	if !j.Enabled() {
		if j.UID != 0 {
			return errors.New("fccompose: a jail UID was given without a jailer binary")
		}
		return nil
	}
	if !filepath.IsAbs(j.JailerBin) {
		return fmt.Errorf("fccompose: jailer path %q must be absolute", j.JailerBin)
	}
	if j.UID < 1000 || j.UID == 65534 || j.UID > 1<<31-2 {
		return fmt.Errorf("fccompose: jail UID %d must be an unprivileged ID (1000 or higher, not nobody)", j.UID)
	}
	return nil
}

func (j SlotJail) proc() string {
	if j.procRoot != "" {
		return j.procRoot
	}
	return "/proc"
}

func (j SlotJail) cgroupDir(id string) string {
	root := j.cgroupRoot
	if root == "" {
		root = "/sys/fs/cgroup"
	}
	return filepath.Join(root, jailParentCgroup, id)
}

func (j SlotJail) own(path string) error {
	if j.chown != nil {
		return j.chown(path, int(j.UID), int(j.UID))
	}
	return os.Lchown(path, int(j.UID), int(j.UID))
}

// jailID names a node's jail. A slot runs one job at a time, so slot and service identify it.
func jailID(slot int64, n CISlotNode) string {
	return fmt.Sprintf("s%02d-%d", slot, n.ServiceID)
}

// jailDirs returns the directory passed as --chroot-base-dir, the node's jail directory, and
// the chroot itself. The base sits beside the slot directories so that drives can be hard
// links: the jail never needs a second copy of an image.
func jailDirs(slot int64, n CISlotNode, fcBin string) (base, dir, root string) {
	base = filepath.Join(filepath.Dir(filepath.Dir(n.VMConfigPath)), "jail")
	dir = filepath.Join(base, filepath.Base(fcBin), jailID(slot, n))
	return base, dir, filepath.Join(dir, "root")
}

// placeReadOnly puts a root-owned, world-readable file in the jail as a hard link, or as a
// copy when a link is impossible or the file is not readable by the jailed user.
func (j SlotJail) placeReadOnly(src, dst string) error {
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	// Linked only if the jailed user can read it and can neither write it nor change its mode.
	if ok && int64(sys.Uid) != j.UID && st.Mode().Perm()&0o006 == 0o004 && (int64(sys.Gid) != j.UID || st.Mode().Perm()&0o020 == 0) {
		if os.Link(src, dst) == nil {
			return nil
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// placeWritable puts a writable drive in the jail, owned by the jailed user: a hard link for a
// file, a device node for a block device.
func (j SlotJail) placeWritable(src, dst string) error {
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeDevice != 0 {
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || st.Mode()&os.ModeCharDevice != 0 {
			return fmt.Errorf("fccompose: %s is not a block device", src)
		}
		if err := syscall.Mknod(dst, syscall.S_IFBLK|0o600, int(sys.Rdev)); err != nil {
			return fmt.Errorf("fccompose: jail device node for %s: %w", src, err)
		}
	} else if err := os.Link(src, dst); err != nil {
		return fmt.Errorf("fccompose: a writable drive must be on the jail's filesystem: %w", err)
	}
	return j.own(dst)
}

// jailedNode is a node whose files are in its jail and which is ready to launch.
type jailedNode struct {
	id   string
	dir  string
	root string
	args []string // jailer arguments
}

// prepare builds one node's chroot from the VM configuration already written for it, and
// returns the jailer command line. Inside the jail every path is a fixed name.
func (j SlotJail) prepare(slot int64, n CISlotNode, fcBin string) (jailedNode, error) {
	fcBin, err := filepath.EvalSymlinks(fcBin)
	if err != nil {
		return jailedNode{}, fmt.Errorf("fccompose: firecracker binary: %w", err)
	}
	base, dir, root := jailDirs(slot, n, fcBin)
	out := jailedNode{id: jailID(slot, n), dir: dir, root: root}
	if err := j.remove(out); err != nil {
		return jailedNode{}, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return jailedNode{}, err
	}
	raw, err := os.ReadFile(n.VMConfigPath)
	if err != nil {
		return jailedNode{}, err
	}
	var cfg FirecrackerSlotVMConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return jailedNode{}, err
	}
	if err := j.placeReadOnly(cfg.BootSource.KernelImagePath, filepath.Join(root, "vmlinux")); err != nil {
		return jailedNode{}, fmt.Errorf("fccompose: jail kernel: %w", err)
	}
	cfg.BootSource.KernelImagePath = "/vmlinux"
	var maxFile int64
	for i, d := range cfg.Drives {
		dst := filepath.Join(root, d.DriveID)
		if d.IsReadOnly {
			err = j.placeReadOnly(d.PathOnHost, dst)
		} else {
			err = j.placeWritable(d.PathOnHost, dst)
			if st, serr := os.Stat(d.PathOnHost); serr == nil && st.Mode().IsRegular() && st.Size() > maxFile {
				maxFile = st.Size()
			}
		}
		if err != nil {
			return jailedNode{}, fmt.Errorf("fccompose: jail drive %s: %w", d.DriveID, err)
		}
		cfg.Drives[i].PathOnHost = "/" + d.DriveID
	}
	cfg.Vsock.UDSPath = "/v.sock"
	raw, err = json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return jailedNode{}, err
	}
	if err := os.WriteFile(filepath.Join(root, "vm.json"), append(raw, '\n'), 0o644); err != nil {
		return jailedNode{}, err
	}
	uid := strconv.FormatInt(j.UID, 10)
	out.args = []string{
		"--id", out.id, "--exec-file", fcBin, "--uid", uid, "--gid", uid,
		"--chroot-base-dir", base, "--new-pid-ns",
		"--cgroup-version", "2", "--parent-cgroup", jailParentCgroup,
		"--cgroup", fmt.Sprintf("memory.high=%d", (cfg.MachineConfig.MemSizeMiB+jailMemOverheadMiB)<<20),
		"--cgroup", fmt.Sprintf("memory.max=%d", (cfg.MachineConfig.MemSizeMiB+jailMemOverheadMiB+jailMemBurstMiB)<<20),
		"--cgroup", fmt.Sprintf("pids.max=%d", jailMaxPids),
		// One CPU more than the guest has, for the VMM's own I/O threads.
		"--cgroup", fmt.Sprintf("cpu.max=%d 100000", (cfg.MachineConfig.VCPUCount+1)*100000),
	}
	if maxFile > 0 {
		// No file the VMM writes, the console log included, may outgrow its largest drive.
		out.args = append(out.args, "--resource-limit", fmt.Sprintf("fsize=%d", maxFile))
	}
	out.args = append(out.args, "--", "--no-api", "--config-file", "/vm.json")
	return out, nil
}

// pid waits for the jailer to write the VMM's host PID.
func (j SlotJail) pid(ctx context.Context, jn jailedNode) (int, error) {
	wait := j.pidWait
	if wait <= 0 {
		wait = 5 * time.Second
	}
	path := filepath.Join(jn.root, filepath.Base(filepath.Dir(jn.dir))+".pid")
	for deadline := time.Now().Add(wait); ; time.Sleep(5 * time.Millisecond) {
		if raw, err := os.ReadFile(path); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && p > 1 {
				return p, nil
			}
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("fccompose: the jailer did not start %s within %s", jn.id, wait)
		}
	}
}

// Verify reads the kernel's own record of a running VMM and returns an error unless every part
// of the jail is in force: the user and group IDs, no capabilities, no supplementary groups,
// the chroot, separate mount and PID namespaces, the cgroup, and, on every thread, a seccomp
// filter and no_new_privs.
func (j SlotJail) Verify(jn jailedNode, pid int) error {
	dir := filepath.Join(j.proc(), strconv.Itoa(pid))
	bad := func(format string, a ...any) error {
		return fmt.Errorf("fccompose: jail %s (pid %d) not in force: %s", jn.id, pid, fmt.Sprintf(format, a...))
	}
	want, err := os.Stat(jn.root)
	if err != nil {
		return bad("chroot directory: %v", err)
	}
	got, err := os.Stat(filepath.Join(dir, "root"))
	if err != nil {
		return bad("process root: %v", err)
	}
	if !os.SameFile(want, got) {
		return bad("the process root is not the jail directory")
	}
	for _, ns := range []string{"mnt", "pid"} {
		own, oerr := os.Readlink(filepath.Join(j.proc(), "self", "ns", ns))
		its, ierr := os.Readlink(filepath.Join(dir, "ns", ns))
		if oerr != nil || ierr != nil || own == its {
			return bad("no separate %s namespace", ns)
		}
	}
	cg, err := os.ReadFile(filepath.Join(dir, "cgroup"))
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(cg)), "/"+jailParentCgroup+"/"+jn.id) {
		return bad("cgroup is %q", strings.TrimSpace(string(cg)))
	}
	tasks, err := os.ReadDir(filepath.Join(dir, "task"))
	if err != nil || len(tasks) == 0 {
		return bad("no threads found")
	}
	id := strconv.FormatInt(j.UID, 10)
	ids := strings.Join([]string{id, id, id, id}, " ")
	for _, t := range tasks {
		raw, err := os.ReadFile(filepath.Join(dir, "task", t.Name(), "status"))
		if err != nil {
			return bad("thread %s: %v", t.Name(), err)
		}
		st := map[string]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok {
				st[k] = strings.Join(strings.Fields(v), " ")
			}
		}
		const noCaps = "0000000000000000"
		for _, c := range []struct{ key, want string }{
			{"Uid", ids}, {"Gid", ids}, {"Groups", ""},
			{"CapEff", noCaps}, {"CapPrm", noCaps}, {"CapInh", noCaps}, {"CapAmb", noCaps},
			{"NoNewPrivs", "1"}, {"Seccomp", "2"},
		} {
			if v, ok := st[c.key]; !ok || v != c.want {
				return bad("thread %s (%s): %s is %q, want %q", t.Name(), st["Name"], c.key, v, c.want)
			}
		}
	}
	return nil
}

// kill ends every process in the node's cgroup and waits until it is empty.
func (j SlotJail) kill(id string) error {
	cg := j.cgroupDir(id)
	if _, err := os.Stat(cg); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.WriteFile(filepath.Join(cg, "cgroup.kill"), []byte("1"), 0o600); err != nil {
		return fmt.Errorf("fccompose: kill jail %s: %w", id, err)
	}
	for i := 0; i < 1000; i++ {
		raw, err := os.ReadFile(filepath.Join(cg, "cgroup.procs"))
		if err != nil || strings.TrimSpace(string(raw)) == "" {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fmt.Errorf("fccompose: processes in jail %s survived being killed", id)
}

// remove stops whatever runs in the jail and deletes its cgroup and chroot.
func (j SlotJail) remove(jn jailedNode) error {
	if err := j.kill(jn.id); err != nil {
		return err
	}
	err := os.Remove(j.cgroupDir(jn.id))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		err = fmt.Errorf("fccompose: remove cgroup of jail %s: %w", jn.id, err)
	}
	return errors.Join(err, os.RemoveAll(jn.dir))
}

// slotRule is one iptables or ip6tables rule. A failure to install a rule that blocks traffic
// stops the slot from booting.
type slotRule struct {
	bin   string
	table string
	op    string // -A or -I
	chain string
	spec  []string
}

func (r slotRule) blocks() bool { return r.spec[len(r.spec)-1] == "DROP" }

func (r slotRule) args(op string) []string {
	var a []string
	if r.table != "" {
		a = append(a, "-t", r.table)
	}
	return append(append(a, op, r.chain), r.spec...)
}

// slotFirewall lists a slot's rules in the order they are installed. Each -I goes above the
// ones before it, so the last FORWARD rule is matched first.
//
// A guest may reach its siblings and the internet. It may not reach another slot, any
// link-local address (169.254.0.0/16 holds the EC2 instance metadata, container credential and
// time services), any service on the host, or anything over IPv6. A jailed VMM process has no
// reason to open a socket, so all traffic from its user ID is dropped. denyTCP lists further
// destination ports the caller does not allow a guest to connect to.
func slotFirewall(plan CISlotPlan, jail SlotJail, denyTCP ...int) []slotRule {
	br := plan.BridgeName
	v4 := func(chain string, spec ...string) slotRule {
		return slotRule{bin: "iptables", op: "-I", chain: chain, spec: spec}
	}
	v6 := func(chain string, spec ...string) slotRule {
		return slotRule{bin: "ip6tables", op: "-I", chain: chain, spec: spec}
	}
	rules := []slotRule{
		{bin: "iptables", table: "nat", op: "-A", chain: "POSTROUTING", spec: []string{"-s", plan.SubnetCIDR, "!", "-d", "172.16.0.0/16", "-j", "MASQUERADE"}},
		v4("FORWARD", "-o", br, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"),
		v4("FORWARD", "-i", br, "-j", "ACCEPT"),
		v4("FORWARD", "-i", br, "-o", br, "-j", "ACCEPT"),
		v4("FORWARD", "-i", br, "-d", "172.16.0.0/16", "!", "-o", br, "-j", "DROP"),
		v4("FORWARD", "-i", br, "-d", "169.254.0.0/16", "-j", "DROP"),
		v4("INPUT", "-i", br, "-j", "DROP"),
		// Replies to the engine's own readiness probes.
		v4("INPUT", "-i", br, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"),
		v6("FORWARD", "-i", br, "-j", "DROP"),
		v6("INPUT", "-i", br, "-j", "DROP"),
	}
	// Out of the slot only: siblings on the bridge may use any port. iptables takes at most 15
	// ports in one multiport rule.
	for len(denyTCP) > 0 {
		n := min(len(denyTCP), 15)
		ports := make([]string, n)
		for i, p := range denyTCP[:n] {
			ports[i] = strconv.Itoa(p)
		}
		denyTCP = denyTCP[n:]
		rules = append(rules, v4("FORWARD", "-i", br, "!", "-o", br, "-p", "tcp", "-m", "multiport", "--dports", strings.Join(ports, ","), "-j", "DROP"))
	}
	if jail.Enabled() {
		uid := strconv.FormatInt(jail.UID, 10)
		rules = append(rules,
			v4("OUTPUT", "-m", "owner", "--uid-owner", uid, "-j", "DROP"),
			v6("OUTPUT", "-m", "owner", "--uid-owner", uid, "-j", "DROP"))
	}
	return rules
}

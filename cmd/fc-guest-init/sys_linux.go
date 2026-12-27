//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

const (
	afVsock      = 40
	vmaddrCIDAny = 0xFFFFFFFF
)

func setupGuestOS() error {
	_ = syscall.Mount("proc", "/proc", "proc", 0, "")
	_ = syscall.Mount("sysfs", "/sys", "sysfs", 0, "")
	_ = syscall.Mount("devtmpfs", "/dev", "devtmpfs", 0, "")
	for _, link := range []struct{ target, path string }{
		{"/proc/self/fd", "/dev/fd"},
		{"/proc/self/fd/0", "/dev/stdin"},
		{"/proc/self/fd/1", "/dev/stdout"},
		{"/proc/self/fd/2", "/dev/stderr"},
	} {
		if _, err := os.Lstat(link.path); err != nil {
			_ = os.Symlink(link.target, link.path)
		}
	}
	_ = os.MkdirAll("/dev/pts", 0o755)
	_ = syscall.Mount("devpts", "/dev/pts", "devpts", 0, "")
	_ = os.MkdirAll("/dev/shm", 0o1777)
	_ = syscall.Mount("tmpfs", "/dev/shm", "tmpfs", 0, "size=256m")
	_ = syscall.Mount("tmpfs", "/tmp", "tmpfs", 0, "size=512m")
	_ = syscall.Mount("tmpfs", "/run", "tmpfs", 0, "size=256m")
	_ = os.WriteFile("/run/resolv.conf", []byte("nameserver 1.1.1.1\nnameserver 8.8.8.8\n"), 0o644)

	if _, err := os.Stat("/dev/vdb"); err == nil {
		_ = os.MkdirAll("/scratch", 0o755)
		if merr := syscall.Mount("/dev/vdb", "/scratch", "ext4", 0, ""); merr != nil {
			_ = exec.Command("mkfs.ext4", "-F", "-q", "/dev/vdb").Run()
			_ = syscall.Mount("/dev/vdb", "/scratch", "ext4", 0, "")
		}
	}
	// A third drive is the tenant's dependency cache. It is mounted under /run because the root
	// filesystem is read-only; an unformatted volume is formatted on first use.
	cmdline, _ := os.ReadFile("/proc/cmdline")
	runnerDev := runnerDevice(string(cmdline))
	if runnerDev != "" {
		_ = os.MkdirAll(runnerMountDir, 0o755)
		if merr := syscall.Mount(runnerDev, runnerMountDir, "ext4", syscall.MS_RDONLY, ""); merr != nil {
			fmt.Fprintf(os.Stderr, "FC_RUNNER_DRIVE_ERROR dev=%s: %v\n", runnerDev, merr)
		}
	}
	if _, err := os.Stat("/dev/vdc"); err == nil && runnerDev != "/dev/vdc" {
		_ = os.MkdirAll("/run/cache", 0o755)
		if merr := syscall.Mount("/dev/vdc", "/run/cache", "ext4", 0, ""); merr != nil {
			_ = exec.Command("mkfs.ext4", "-F", "-q", "/dev/vdc").Run()
			_ = syscall.Mount("/dev/vdc", "/run/cache", "ext4", 0, "")
		}
	}
	return nil
}

func mountTmpfs(target, sizeOpt string) error {
	_ = os.MkdirAll(target, 0o755)
	return syscall.Mount("tmpfs", target, "tmpfs", 0, "size="+sizeOpt)
}

func mountOverlay(lowerDir, upperDir, workDir, mergedDir string) error {
	for _, d := range []string{upperDir, workDir, mergedDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", lowerDir, upperDir, workDir)
	return syscall.Mount("overlay", mergedDir, "overlay", 0, opts)
}

// enterWritableRoot lays the read-only root under a layer kept in dir, on the job's own drive, and
// makes the result this machine's root. Everything mounted so far moves along.
func enterWritableRoot(dir, at string) error {
	if err := mountOverlay("/", dir+"/upper", dir+"/work", at); err != nil {
		return fmt.Errorf("overlay: %w", err)
	}
	for _, m := range []string{"/proc", "/sys", "/dev", "/run", "/tmp", "/scratch"} {
		if err := syscall.Mount(m, at+m, "", syscall.MS_MOVE, ""); err != nil {
			return fmt.Errorf("move %s: %w", m, err)
		}
	}
	if err := os.Chdir(at); err != nil {
		return err
	}
	if err := syscall.Mount(".", "/", "", syscall.MS_MOVE, ""); err != nil {
		return fmt.Errorf("move root: %w", err)
	}
	if err := syscall.Chroot("."); err != nil {
		return fmt.Errorf("chroot: %w", err)
	}
	return os.Chdir("/")
}

func syncGuestDisks() {
	syscall.Sync()
}

// tcsbrk with the argument 1 is tcdrain: it returns when everything written to a terminal has left it.
const tcsbrk = 0x5409

// drainConsole waits until what was written to f has left the terminal. A file that is no
// terminal gives an error and waits for nothing.
func drainConsole(f *os.File) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), tcsbrk, 1); errno != 0 {
		return errno
	}
	return nil
}

// poweroffGuest ends the guest. Its last line on the console says how the work ended, and the host
// reads it there; on a fast host the restart came in the middle of that line and the host saw no
// ending at all. So the console is emptied first.
func poweroffGuest() {
	_ = drainConsole(os.Stdout)
	_ = drainConsole(os.Stderr)
	syscall.Sync()
	_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_RESTART)
}

func configureGuestNetwork(guestIP, gatewayIP string) error {
	if err := configureIPv4Iface("lo", "127.0.0.1", "255.0.0.0"); err != nil {
		return err
	}
	if err := configureIPv4Iface("eth0", guestIP, "255.255.255.0"); err != nil {
		return err
	}
	if gatewayIP != "" {
		for _, ipBin := range []string{"/usr/sbin/ip", "/sbin/ip", "/bin/ip"} {
			if _, err := os.Stat(ipBin); err == nil {
				_ = exec.Command(ipBin, "route", "replace", "default", "via", gatewayIP, "dev", "eth0").Run()
				break
			}
		}
	}
	return nil
}

func configureIPv4Iface(ifName, ipStr, maskStr string) error {
	ip := net.ParseIP(ipStr).To4()
	mask := net.ParseIP(maskStr).To4()
	if ip == nil || mask == nil {
		return fmt.Errorf("invalid IPv4 %s/%s", ipStr, maskStr)
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()

	setAddr := func(reqCode uintptr, addr [4]byte) error {
		var ifr [40]byte
		copy(ifr[:15], ifName)
		binary.NativeEndian.PutUint16(ifr[16:18], uint16(syscall.AF_INET))
		copy(ifr[20:24], addr[:])
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), reqCode, uintptr(unsafe.Pointer(&ifr[0])))
		if errno != 0 {
			return errno
		}
		return nil
	}

	var ip4, mask4 [4]byte
	copy(ip4[:], ip)
	copy(mask4[:], mask)
	if err := setAddr(syscall.SIOCSIFADDR, ip4); err != nil {
		return fmt.Errorf("SIOCSIFADDR %s: %w", ifName, err)
	}
	if err := setAddr(syscall.SIOCSIFNETMASK, mask4); err != nil {
		return fmt.Errorf("SIOCSIFNETMASK %s: %w", ifName, err)
	}

	var ifr [40]byte
	copy(ifr[:15], ifName)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCGIFFLAGS, uintptr(unsafe.Pointer(&ifr[0]))); errno != 0 {
		return errno
	}
	flags := binary.NativeEndian.Uint16(ifr[16:18])
	flags |= uint16(syscall.IFF_UP | syscall.IFF_RUNNING)
	binary.NativeEndian.PutUint16(ifr[16:18], flags)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCSIFFLAGS, uintptr(unsafe.Pointer(&ifr[0]))); errno != 0 {
		return errno
	}
	return nil
}

func listenVsock(port uint32) (func() (io.ReadWriteCloser, error), error) {
	fd, _, errno := syscall.Syscall(syscall.SYS_SOCKET, afVsock, syscall.SOCK_STREAM, 0)
	if errno != 0 {
		return nil, fmt.Errorf("socket(AF_VSOCK): %w", errno)
	}
	var sa [16]byte
	binary.NativeEndian.PutUint16(sa[0:2], afVsock)
	binary.NativeEndian.PutUint32(sa[4:8], port)
	binary.NativeEndian.PutUint32(sa[8:12], vmaddrCIDAny)

	if _, _, berr := syscall.Syscall(syscall.SYS_BIND, fd, uintptr(unsafe.Pointer(&sa[0])), uintptr(len(sa))); berr != 0 {
		_ = syscall.Close(int(fd))
		return nil, fmt.Errorf("bind(AF_VSOCK:%d): %w", port, berr)
	}
	if _, _, lerr := syscall.Syscall(syscall.SYS_LISTEN, fd, 16, 0); lerr != 0 {
		_ = syscall.Close(int(fd))
		return nil, fmt.Errorf("listen(AF_VSOCK:%d): %w", port, lerr)
	}

	acceptFn := func() (io.ReadWriteCloser, error) {
		var peer [16]byte
		peerLen := uint32(len(peer))
		cfd, _, aerr := syscall.Syscall6(
			syscall.SYS_ACCEPT4,
			fd,
			uintptr(unsafe.Pointer(&peer[0])),
			uintptr(unsafe.Pointer(&peerLen)),
			syscall.SOCK_CLOEXEC,
			0,
			0,
		)
		if aerr != 0 {
			return nil, aerr
		}
		return os.NewFile(cfd, "vsock-conn"), nil
	}
	return acceptFn, nil
}

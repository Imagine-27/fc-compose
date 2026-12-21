//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"unsafe"
)

const (
	afVsock       = 40
	vmaddrCIDAny  = 0xFFFFFFFF
)

func setupGuestOS() error {
	_ = os.MkdirAll("/proc", 0o555)
	_ = os.MkdirAll("/dev", 0o755)
	_ = os.MkdirAll("/tmp", 0o1777)
	_ = syscall.Mount("proc", "/proc", "proc", 0, "")
	return nil
}

func configureGuestNetwork(guestIP string) error {
	if err := configureIPv4Iface("lo", "127.0.0.1", "255.0.0.0"); err != nil {
		return err
	}
	return configureIPv4Iface("eth0", guestIP, "255.255.255.0")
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
	// struct sockaddr_vm (16 bytes): family(u16), reserved1(u16), port(u32), cid(u32), flags+zero(4B)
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

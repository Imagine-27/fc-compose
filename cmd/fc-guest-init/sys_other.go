//go:build !linux

package main

import (
	"errors"
	"io"
)

func setupGuestOS() error {
	return nil
}

func mountTmpfs(_, _ string) error {
	return nil
}

func mountOverlay(_, _, _, _ string) error {
	return nil
}

func enterWritableRoot(_, _ string) error {
	return nil
}

func syncGuestDisks() {}

func poweroffGuest() {}

func configureGuestNetwork(_, _ string) error {
	return nil
}

func listenVsock(_ uint32) (func() (io.ReadWriteCloser, error), error) {
	return nil, errors.New("AF_VSOCK requires Linux guest kernel")
}

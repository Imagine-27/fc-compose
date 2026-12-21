//go:build !linux

package main

import (
	"errors"
	"io"
)

func setupGuestOS() error {
	return nil
}

func configureGuestNetwork(_ string) error {
	return nil
}

func listenVsock(_ uint32) (func() (io.ReadWriteCloser, error), error) {
	return nil, errors.New("AF_VSOCK requires Linux guest kernel")
}

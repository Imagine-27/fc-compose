//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A terminal is emptied without an error; a plain file is refused and nothing waits.
func TestDrainConsole(t *testing.T) {
	plain, err := os.Create(filepath.Join(t.TempDir(), "plain"))
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if err := drainConsole(plain); err == nil {
		t.Fatal("a plain file was emptied as if it were a terminal")
	}
	pty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no terminal to try: %v", err)
	}
	defer pty.Close()
	if err := drainConsole(pty); err != nil {
		t.Fatalf("a terminal with nothing written to it: %v", err)
	}
}

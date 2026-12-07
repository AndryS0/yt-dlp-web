//go:build linux

package main

import (
	"os"
	"testing"
)

func TestIsRAMBacked(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("no /dev/shm")
	}
	if ok, err := isRAMBacked("/dev/shm"); err != nil || !ok {
		t.Errorf("/dev/shm should be tmpfs: %v, %v", ok, err)
	}
	if ok, err := isRAMBacked("/proc"); err != nil || ok {
		t.Errorf("/proc is not tmpfs: %v, %v", ok, err)
	}
}

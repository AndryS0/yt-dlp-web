//go:build unix

package main

import "syscall"

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

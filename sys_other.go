//go:build !linux && !windows

package main

import "errors"

func afterStart(pid int) {}

// diskFree is only implemented for Linux and Windows; elsewhere the
// free-space checks are skipped (the storage quota still applies).
func diskFree(path string) (int64, error) { return 0, errors.ErrUnsupported }

func isRAMBacked(path string) (bool, error) { return false, errors.ErrUnsupported }

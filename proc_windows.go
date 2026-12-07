//go:build windows

package main

import (
	"errors"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"
)

const belowNormalPriorityClass = 0x00004000

// prepareCmd runs yt-dlp below normal priority (children inherit it) and
// makes cancel kill the whole process tree, including ffmpeg and deno.
func prepareCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: belowNormalPriorityClass, HideWindow: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := kill.Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

func afterStart(pid int) {}

// isRAMBacked can't tell a RAM disk (e.g. ImDisk) apart on Windows.
func isRAMBacked(path string) (bool, error) { return false, errors.ErrUnsupported }

var procGetDiskFreeSpaceEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")

func diskFree(path string) (int64, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var avail, total, free uint64
	r, _, callErr := procGetDiskFreeSpaceEx.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&free)))
	if r == 0 {
		return 0, callErr
	}
	return int64(avail), nil
}

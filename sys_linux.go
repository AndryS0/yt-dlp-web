//go:build linux

package main

import (
	"os"
	"strconv"
	"syscall"
)

// afterStart lowers the priority of a freshly started yt-dlp and makes it the
// preferred victim of the OOM killer. Children (ffmpeg, deno) inherit both,
// so under memory pressure the kernel kills a download, not the dashboard.
func afterStart(pid int) {
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, pid, 10)
	_ = os.WriteFile("/proc/"+strconv.Itoa(pid)+"/oom_score_adj", []byte("1000"), 0)
}

// isRAMBacked reports whether path is on tmpfs or ramfs.
func isRAMBacked(path string) (bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return false, err
	}
	const tmpfsMagic, ramfsMagic = 0x01021994, 0x858458f6
	t := uint32(st.Type)
	return t == tmpfsMagic || t == ramfsMagic, nil
}

func diskFree(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

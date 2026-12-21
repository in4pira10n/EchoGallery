package service

import (
	"io/fs"
	"syscall"
	"time"
)

func fileCreationTime(_ string, info fs.FileInfo) time.Time {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && (stat.Birthtimespec.Sec != 0 || stat.Birthtimespec.Nsec != 0) {
		return time.Unix(stat.Birthtimespec.Sec, stat.Birthtimespec.Nsec)
	}
	return time.Time{}
}

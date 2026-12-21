//go:build !darwin && !linux && !windows

package service

import (
	"io/fs"
	"time"
)

func fileCreationTime(_ string, _ fs.FileInfo) time.Time {
	return time.Time{}
}

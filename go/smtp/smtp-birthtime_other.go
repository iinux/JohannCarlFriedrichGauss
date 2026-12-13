//go:build !linux

package main

import (
	"os"
	"time"
)

// creationTime 返回文件的创建时间
// 非 Linux 平台没有 statx，用修改时间代替
func creationTime(path string, info os.FileInfo) time.Time {
	return info.ModTime()
}

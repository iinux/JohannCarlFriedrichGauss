//go:build linux

package main

import (
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	statxMaskBasic = 0x000007ff // STATX_BASIC_STATS
	statxMaskBtime = 0x00000800 // STATX_BTIME，创建时间
	statxSize      = 256        // sizeof(struct statx)
	atFdcwd        = ^uint(99)  // AT_FDCWD
)

// statxTime 对应内核的 struct statx_timestamp
type statxTime struct {
	Sec  int64
	Nsec uint32
	_    int32
}

// statxBuf 对应内核的 struct statx，字段顺序和大小必须保持一致
type statxBuf struct {
	Mask           uint32
	Blksize        uint32
	Attributes     uint64
	Nlink          uint32
	Uid            uint32
	Gid            uint32
	Mode           uint16
	_              uint16
	Ino            uint64
	Size           uint64
	Blocks         uint64
	AttributesMask uint64
	Atime          statxTime
	Btime          statxTime
	Ctime          statxTime
	Mtime          statxTime
	RdevMajor      uint32
	RdevMinor      uint32
	DevMajor       uint32
	DevMinor       uint32
	MntID          uint64
	DioMemAlign    uint32
	DioOffsetAlign uint32
	_              [12]uint64
}

// sysStatx 各架构的 statx 系统调用号，不支持的架构为 0
var sysStatx = map[string]uintptr{
	"amd64":   332,
	"arm64":   291,
	"riscv64": 291,
	"loong64": 291,
	"386":     383,
	"arm":     397,
	"ppc64":   383,
	"ppc64le": 383,
	"s390x":   379,
}[runtime.GOARCH]

// creationTime 返回文件的创建时间
// 优先取 statx 的 btime（真实创建时间），内核或文件系统不支持时退回状态变更时间
func creationTime(path string, info os.FileInfo) time.Time {
	if t, ok := statxBirthTime(path); ok {
		return t
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Ctim.Sec, st.Ctim.Nsec)
	}
	return info.ModTime()
}

// statxBirthTime 通过 statx 系统调用读取文件的创建时间
func statxBirthTime(path string) (time.Time, bool) {
	if sysStatx == 0 {
		return time.Time{}, false
	}

	name, err := syscall.BytePtrFromString(path)
	if err != nil {
		return time.Time{}, false
	}

	var st statxBuf
	// dirfd=AT_FDCWD, flags=0(跟随符号链接), mask=基本属性+创建时间
	ret, _, errno := syscall.Syscall6(sysStatx, uintptr(atFdcwd), uintptr(unsafe.Pointer(name)),
		0, statxMaskBasic|statxMaskBtime, uintptr(unsafe.Pointer(&st)), 0)
	if errno != 0 {
		return time.Time{}, false
	}
	// 新内核返回 0，旧内核返回 struct statx 的大小
	if ret != 0 && ret != statxSize {
		return time.Time{}, false
	}
	// 内核没有填创建时间
	if st.Mask&statxMaskBtime == 0 {
		return time.Time{}, false
	}

	return time.Unix(st.Btime.Sec, int64(st.Btime.Nsec)), true
}

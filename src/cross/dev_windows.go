//go:build windows

package main

// Windows 下的设备尺寸探测。
//
// 交叉编译到 Windows 主要是为了让命令行版（--write-put / --write-del /
// --write-back）在 Windows 上也能用：图形界面版在 src/windows 里，是另一套入口。

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

const osTag = "windows"

// ioctlDiskGetLengthInfo：IOCTL_DISK_GET_LENGTH_INFO，返回设备的字节长度。
const ioctlDiskGetLengthInfo = 0x0007405C

func deviceSize(f *os.File, hint int64) int64 {
	h := windows.Handle(f.Fd())

	// 普通文件走这条路。
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err == nil {
		if size := int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow); size > 0 {
			return size
		}
	}

	// 物理盘、卷（\\.\PhysicalDrive0、\\.\C:）没有文件大小，用磁盘长度查询。
	var length int64
	var returned uint32
	err := windows.DeviceIoControl(h, ioctlDiskGetLengthInfo,
		nil, 0,
		(*byte)(unsafe.Pointer(&length)), uint32(unsafe.Sizeof(length)),
		&returned, nil)
	if err == nil && length > 0 {
		return length
	}
	return hint
}

// isBlockDevice：Windows 没有块设备的概念，原始盘在 Go 里也只是普通文件句柄。
func isBlockDevice(fi os.FileInfo) bool { return false }

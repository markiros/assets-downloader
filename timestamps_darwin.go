package main

import (
	"os"
	"syscall"
	"time"
	"unsafe"
)

func setFileModificationTime(file *os.File, modified time.Time) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}

	// Setting mtime alone can move birth time back on macOS. Set both
	// attributes together using the staged file descriptor.
	const (
		attrBitMapCount = 5
		attrCreateTime  = 0x00000200
		attrModifyTime  = 0x00000400
	)
	attrs := struct {
		count, reserved uint16
		common          uint32
		other           [4]uint32
	}{
		count:  attrBitMapCount,
		common: attrCreateTime | attrModifyTime,
	}
	times := [2]syscall.Timespec{
		info.Sys().(*syscall.Stat_t).Birthtimespec,
		{Sec: modified.Unix()},
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_FSETATTRLIST, file.Fd(),
		uintptr(unsafe.Pointer(&attrs)), uintptr(unsafe.Pointer(&times)), unsafe.Sizeof(times), 0, 0)
	if errno != 0 {
		return os.NewSyscallError("fsetattrlist", errno)
	}
	return nil
}

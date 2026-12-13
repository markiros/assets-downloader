package main

import (
	"os"
	"syscall"
	"time"
	"unsafe"
)

func setFileModificationTime(file *os.File, modified time.Time) error {
	const utimeOmit = (1 << 30) - 2
	times := [2]syscall.Timespec{
		{Nsec: utimeOmit},
		{Sec: modified.Unix()},
	}
	// The Linux futimens ABI uses a null path to act on the descriptor.
	_, _, errno := syscall.Syscall6(syscall.SYS_UTIMENSAT, file.Fd(), 0,
		uintptr(unsafe.Pointer(&times)), 0, 0, 0)
	if errno != 0 {
		return os.NewSyscallError("utimensat", errno)
	}
	return nil
}

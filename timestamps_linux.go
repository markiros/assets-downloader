package main

import (
	"os"
	"syscall"
	"time"
)

func setFileModificationTime(file *os.File, modified time.Time) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	accessed := info.Sys().(*syscall.Stat_t).Atim
	times := []syscall.Timeval{
		{Sec: accessed.Sec, Usec: accessed.Nsec / 1000},
		{Sec: modified.Unix()},
	}
	return syscall.Futimes(int(file.Fd()), times)
}

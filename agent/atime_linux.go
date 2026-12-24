package main

import (
	"syscall"
	"time"
)

func accessed(p string) (time.Time, error) {
	var st syscall.Stat_t
	err := syscall.Lstat(p, &st)
	return time.Unix(st.Atim.Unix()), err
}

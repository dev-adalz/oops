package oops

import "syscall"

func statTimes(st *syscall.Stat_t) (m, c int64) { return st.Mtimespec.Nano(), st.Ctimespec.Nano() }

var openers = [][]string{{"open"}}

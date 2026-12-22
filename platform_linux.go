package main

import "syscall"

func statTimes(st *syscall.Stat_t) (m, c int64) { return st.Mtim.Nano(), st.Ctim.Nano() }

var openers = [][]string{{"wslview"}, {"xdg-open"}, {"explorer.exe"}}

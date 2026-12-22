//go:build linux || darwin

package oops

import (
	"os"
	"os/exec"
	"syscall"
)

func statEntry(rel string, fi os.FileInfo) Entry {
	st := fi.Sys().(*syscall.Stat_t)
	e := Entry{Path: rel, Mode: uint32(st.Mode) & 07777, Size: st.Size, Ino: st.Ino}
	e.Mtime, e.Ctime = statTimes(st)
	switch uint32(st.Mode) & syscall.S_IFMT {
	case syscall.S_IFREG:
		e.Kind = kindFile
	case syscall.S_IFDIR:
		e.Kind, e.Size = kindDir, 0
	case syscall.S_IFLNK:
		e.Kind, e.Size = kindLink, 0
	default:
		e.Kind, e.Size = kindBlocked, 0
	}
	return e
}

func openNoFollow(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func freeBytes(dir string) (int64, bool) {
	var fs syscall.Statfs_t
	if syscall.Statfs(dir, &fs) != nil {
		return 0, false
	}
	return int64(fs.Bavail) * int64(fs.Bsize), true
}

func lockFile(f *os.File, exclusive, wait bool) error {
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		if err := syscall.Flock(int(f.Fd()), how); err != syscall.EINTR {
			return err
		}
	}
}

func chmodRaw(p string, mode uint32) error { return syscall.Chmod(p, mode) }
func removeDir(p string) error             { return syscall.Rmdir(p) }
func removeFile(p string) error            { return syscall.Unlink(p) }
func replaceFile(tmp, dst string) error    { return os.Rename(tmp, dst) }
func inUse(err error) bool                 { return false }
func writable(p string) bool               { return syscall.Access(p, 2) == nil }

func signalExit(e *exec.ExitError) int {
	return 128 + int(e.Sys().(syscall.WaitStatus).Signal())
}

func detach(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func entryInfo(de os.DirEntry, _ string) (os.FileInfo, error) { return de.Info() }

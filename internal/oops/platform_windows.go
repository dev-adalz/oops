package oops

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

var (
	kernel32   = syscall.NewLazyDLL("kernel32.dll")
	lockFileEx = kernel32.NewProc("LockFileEx")
	diskFree   = kernel32.NewProc("GetDiskFreeSpaceExW")
)

// Windows has no change time that programs cannot set, so an edit that keeps
// both size and date is only noticed on Linux and macOS.
func statEntry(rel string, fi os.FileInfo) Entry {
	e := Entry{Path: rel, Mode: uint32(fi.Mode().Perm()), Size: fi.Size(), Mtime: fi.ModTime().UnixNano()}
	e.Ctime = e.Mtime
	switch {
	case fi.Mode().IsRegular():
		e.Kind = kindFile
	case fi.IsDir():
		e.Kind, e.Size = kindDir, 0
	case fi.Mode()&os.ModeSymlink != 0:
		e.Kind, e.Size = kindLink, 0
	default:
		e.Kind, e.Size = kindBlocked, 0
	}
	return e
}

func openNoFollow(p string) (*os.File, error) {
	if fi, err := os.Lstat(p); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	return os.Open(p)
}

func freeBytes(dir string) (int64, bool) {
	p, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return 0, false
	}
	var free int64
	r, _, _ := diskFree.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), 0, 0)
	return free, r != 0
}

func lockFile(f *os.File, exclusive, wait bool) error {
	var flags uintptr
	if exclusive {
		flags |= 2
	}
	if !wait {
		flags |= 1
	}
	var ov syscall.Overlapped
	r, _, err := lockFileEx.Call(f.Fd(), flags, 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
	if r == 0 {
		return err
	}
	return nil
}

func chmodRaw(p string, mode uint32) error { return os.Chmod(p, os.FileMode(mode&0777)) }
func removeDir(p string) error             { return os.Remove(p) }
func removeFile(p string) error            { return os.Remove(p) }

func replaceFile(tmp, dst string) error {
	if fi, err := os.Lstat(dst); err == nil && fi.Mode()&0200 == 0 {
		os.Chmod(dst, 0666) // Windows refuses to replace read-only files
	}
	return os.Rename(tmp, dst)
}

func writable(p string) bool { return true }

// inUse reports whether another program had the file open or locked.
func inUse(err error) bool {
	var e syscall.Errno
	return errors.As(err, &e) && (e == 32 || e == 33) // ERROR_SHARING_VIOLATION, ERROR_LOCK_VIOLATION
}

func signalExit(e *exec.ExitError) int { return 1 }

func detach(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000008 | 0x00000200}
}

var openers = [][]string{{"rundll32", "url.dll,FileProtocolHandler"}}

// entryInfo asks the file itself. What a Windows folder listing says about size
// and date can lag behind, which would make a fresh edit look unchanged.
func entryInfo(_ os.DirEntry, p string) (os.FileInfo, error) { return os.Lstat(p) }

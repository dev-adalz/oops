package oops

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Entry kinds. kindBlocked marks anything we could not capture (unreadable
// files, sockets, devices). Undo never touches those.
const (
	kindFile    = 'f'
	kindDir     = 'd'
	kindLink    = 'l'
	kindBlocked = 'u'
	kindAbsent  = 'x' // only in sparse snapshots: "this path did not exist"
)

type Entry struct {
	Path  string // slash-separated, relative to the snapshot root
	Kind  byte
	Mode  uint32 // permission bits including setuid/setgid/sticky
	Size  int64
	Mtime int64
	Ctime int64
	Ino   uint64
	Hash  [32]byte
	Link  string
}

type scanOpts struct {
	store    *Store // nil: hash only, copy nothing
	exclude  []string
	scope    string // only this relative path; "" means everything
	prev     []Entry
	maxBytes int64
	maxFiles int64
	keepFree int64
	maxRead  int64
}

type scanResult struct {
	entries  []Entry
	newBytes int64 // bytes added to the store
	bytes    int64
	files    int
	blocked  []string
}

func excluded(rel string, pats []string) bool {
	for _, p := range pats {
		if ok, _ := path.Match(p, path.Base(rel)); ok {
			return true
		}
		if ok, _ := path.Match(p, rel); ok {
			return true
		}
	}
	return false
}

func within(p, scope string) bool {
	return scope == "" || p == scope || strings.HasPrefix(p, scope+"/")
}

// inside is within for real filesystem paths.
func inside(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func scan(root string, o scanOpts) (*scanResult, error) {
	started := time.Now().UnixNano()
	var (
		mu      sync.Mutex
		entries []Entry
		wg      sync.WaitGroup
		count   atomic.Int64
		tooMany atomic.Bool
		sem     = make(chan struct{}, runtime.NumCPU()*2)
	)
	storeDir := storePath()
	var walk func(rel string)
	walk = func(rel string) {
		defer wg.Done()
		sem <- struct{}{}
		defer func() { <-sem }()
		if tooMany.Load() {
			return
		}
		des, err := os.ReadDir(filepath.Join(root, rel))
		if err != nil {
			mu.Lock()
			for i := range entries {
				if entries[i].Path == rel {
					entries[i].Kind = kindBlocked
				}
			}
			if rel == "" {
				entries = append(entries, Entry{Path: ".", Kind: kindBlocked})
			}
			mu.Unlock()
			return
		}
		local := make([]Entry, 0, len(des))
		var dirs []string
		for _, de := range des {
			r := path.Join(rel, de.Name())
			abs := filepath.Join(root, r)
			if abs == storeDir || excluded(r, o.exclude) {
				continue
			}
			fi, err := entryInfo(de, abs)
			if err != nil {
				if !os.IsNotExist(err) {
					local = append(local, Entry{Path: r, Kind: kindBlocked})
				}
				continue
			}
			e := statEntry(r, fi)
			if e.Kind == kindLink {
				if e.Link, err = os.Readlink(abs); err != nil {
					e.Kind = kindBlocked
				}
			}
			if e.Kind == kindDir {
				dirs = append(dirs, r)
			}
			local = append(local, e)
		}
		if n := count.Add(int64(len(local))); o.maxFiles > 0 && n > o.maxFiles {
			tooMany.Store(true)
			return
		}
		mu.Lock()
		entries = append(entries, local...)
		mu.Unlock()
		for _, d := range dirs {
			wg.Add(1)
			go walk(d)
		}
	}

	if o.scope == "" {
		wg.Add(1)
		walk("")
	} else if fi, err := os.Lstat(filepath.Join(root, o.scope)); err == nil {
		e := statEntry(o.scope, fi)
		if e.Kind == kindLink {
			e.Link, _ = os.Readlink(filepath.Join(root, o.scope))
		}
		entries = append(entries, e)
		if e.Kind == kindDir {
			wg.Add(1)
			walk(o.scope)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	wg.Wait()
	if tooMany.Load() {
		return nil, fail("too_big", fmt.Sprintf("more than %d files in %s", o.maxFiles, root),
			"pick a smaller folder, or raise --max-files")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	if len(entries) > 0 && entries[0].Path == "." && entries[0].Kind == kindBlocked {
		return nil, fail("unreadable", "cannot read "+root, "check the folder's permissions")
	}

	// A file whose size, times and inode are all unchanged does not need to be
	// read again. ctime cannot be set by programs, so a rewritten file with a
	// faked mtime is still noticed. Files touched within the last moments of
	// the previous scan carry Ctime 0 and are always re-read.
	res := &scanResult{}
	var todo []int
	var need int64
	j := 0
	for i := range entries {
		e := &entries[i]
		if e.Kind != kindFile {
			continue
		}
		for j < len(o.prev) && o.prev[j].Path < e.Path {
			j++
		}
		if j < len(o.prev) {
			p := &o.prev[j]
			if p.Path == e.Path && p.Kind == kindFile && p.Ctime != 0 && p.Ctime == e.Ctime &&
				p.Mtime == e.Mtime && p.Size == e.Size && p.Ino == e.Ino {
				e.Hash = p.Hash
				continue
			}
		}
		todo = append(todo, i)
		need += e.Size
	}
	if o.store != nil {
		free, ok := freeBytes(o.store.dir)
		// noRoom says whether copying n more bytes is too much, and why.
		noRoom := func(n int64) error {
			switch {
			case n <= 0:
				return nil
			case o.maxBytes > 0 && n > o.maxBytes && o.maxRead > 0:
				return fail("too_big", fmt.Sprintf("it has over %s to copy; run `oops save` on it once, and later changes are covered", human(o.maxBytes)), "")
			case o.maxBytes > 0 && n > o.maxBytes:
				return fail("too_big", fmt.Sprintf("%s would need copying, over the %s limit", human(n), human(o.maxBytes)),
					"pick a smaller folder, use --exclude, or raise --max-size (e.g. --max-size 100GB)")
			case ok && o.keepFree > 0 && n > free-o.keepFree:
				// No amounts in this message or the first one: agents hit them on
				// every step, and hooks only stay quiet about a message they have
				// already shown.
				return fail("disk_full", fmt.Sprintf("the disk is almost full, and automatic snapshots leave %s free", human(o.keepFree)),
					"free some space, or set OOPS_MIN_FREE lower or OOPS_HOME to a bigger disk")
			case ok && n > free-free/20:
				return fail("disk_full", fmt.Sprintf("needs %s but only %s is free", human(n), human(free)),
					"free some space, or set OOPS_HOME to a bigger disk")
			}
			return nil
		}
		if o.maxRead > 0 && need > o.maxRead {
			return nil, fail("too_big", fmt.Sprintf("more than %s changed, too much to read around every step", human(o.maxRead)), "")
		}
		if err := noRoom(need); err != nil {
			// A big file that is already stored in parts may need only a few new
			// ones. Which ones is known only while reading, so leave those files
			// out here and count what they really add.
			edited := o.store.editedBigFiles(entries, todo, o.prev)
			if edited == 0 {
				return nil, err
			}
			if err := noRoom(need - edited); err != nil {
				return nil, err
			}
			var added atomic.Int64
			added.Store(need - edited)
			o.store.adding = func(n int64) error { return noRoom(added.Add(n)) }
			defer func() { o.store.adding = nil }()
		}
	}

	var firstErr atomic.Pointer[error]
	var newBytes, next atomic.Int64
	var hw sync.WaitGroup
	for w := 0; w < min(runtime.NumCPU(), len(todo)); w++ {
		hw.Add(1)
		go func() {
			defer hw.Done()
			buf := make([]byte, 256<<10)
			for {
				k := int(next.Add(1)) - 1
				if k >= len(todo) || firstErr.Load() != nil {
					return
				}
				e := &entries[todo[k]]
				n, err := capture(root, e, o.store, buf, started)
				newBytes.Add(n)
				if err != nil {
					firstErr.CompareAndSwap(nil, &err)
				}
			}
		}()
	}
	hw.Wait()
	if p := firstErr.Load(); p != nil {
		return nil, *p
	}
	kept := entries[:0]
	for _, e := range entries {
		switch e.Kind {
		case 0:
			continue // vanished while we were reading
		case kindFile:
			res.files++
			res.bytes += e.Size
		case kindBlocked:
			res.blocked = append(res.blocked, e.Path)
		}
		kept = append(kept, e)
	}
	res.entries = kept
	res.newBytes = newBytes.Load()
	return res, nil
}

// capture hashes one file and, when a store is given, copies it in. Problems
// reading the file mark it blocked; problems writing the store are returned.
func capture(root string, e *Entry, s *Store, buf []byte, started int64) (int64, error) {
	f, err := openNoFollow(filepath.Join(root, e.Path))
	if err != nil {
		if os.IsNotExist(err) {
			e.Kind = 0
		} else {
			e.Kind = kindBlocked
		}
		return 0, nil
	}
	defer f.Close()
	h := sha256.New()
	var n, stored int64
	if s == nil {
		n, err = io.CopyBuffer(struct{ io.Writer }{h}, struct{ io.Reader }{f}, buf)
		if err != nil {
			e.Kind = kindBlocked
			return 0, nil
		}
		h.Sum(e.Hash[:0])
	} else {
		var readErr error
		n, stored, readErr, err = s.put(f, h, buf, &e.Hash)
		if err != nil {
			return 0, err
		}
		if readErr != nil {
			e.Kind = kindBlocked
			return 0, nil
		}
	}
	// If it changed while being read, or so recently that a same-tick write
	// could hide, make the next scan look again.
	fi, err := f.Stat()
	if err != nil {
		e.Ctime = 0
	} else if now := statEntry(e.Path, fi); now.Ctime != e.Ctime || now.Size != n || e.Ctime > started-int64(20*time.Millisecond) {
		e.Ctime = 0
	}
	e.Size = n
	return stored, nil
}

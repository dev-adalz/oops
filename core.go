package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// Fail is an error an agent can act on: a stable code plus what to do next.
type Fail struct{ Code, Msg, Hint string }

func (f *Fail) Error() string { return f.Msg }

func fail(code, msg, hint string) error { return &Fail{code, msg, hint} }

const (
	defaultMaxBytes = 20 << 30
	defaultMaxFiles = 5_000_000
)

type Limits struct{ Bytes, Files int64 }

type SaveResult struct {
	OK        bool     `json:"ok"`
	ID        string   `json:"id"`
	Root      string   `json:"root"`
	Files     int      `json:"files"`
	Bytes     int64    `json:"bytes"`
	Copied    int64    `json:"copied_bytes"`
	Unchanged bool     `json:"unchanged,omitempty"`
	Blocked   []string `json:"not_protected,omitempty"`
	BlockedN  int      `json:"not_protected_total,omitempty"`
	Ms        int64    `json:"ms"`
}

func absPath(p string) (string, error) {
	a, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return realPath(a), nil
}

func doSave(p, msg string, exclude []string, lim Limits) (*SaveResult, error) {
	t0 := time.Now()
	root, err := absPath(p)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(root)
	if err != nil {
		return nil, fail("not_found", "no such folder: "+root, "check the path")
	}
	if !fi.IsDir() {
		return nil, fail("not_a_folder", root+" is a file", "save its folder instead: "+filepath.Dir(root))
	}
	if !utf8.ValidString(root) {
		return nil, fail("bad_path", "the folder's path is not valid UTF-8", "rename the folder")
	}
	for _, x := range exclude {
		if _, err := path.Match(x, ""); err != nil {
			return nil, fail("usage", "bad --exclude pattern: "+x, "use a name or glob like node_modules or *.iso")
		}
	}
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	if within(root, s.dir) {
		return nil, fail("bad_path", "that is oops's own storage", "pick another folder")
	}
	prev, prevMeta := s.latestSave(root)
	r, err := scan(root, scanOpts{store: s, exclude: exclude, prev: prev, maxBytes: lim.Bytes, maxFiles: lim.Files})
	if err != nil {
		return nil, err
	}
	out := &SaveResult{OK: true, Root: root, Files: r.files, Bytes: r.bytes, Copied: r.newBytes,
		Blocked: head(r.blocked, 20), BlockedN: len(r.blocked)}
	if msg == "" && prevMeta != nil && strings.Join(prevMeta.Exclude, "\x00") == strings.Join(exclude, "\x00") && sameTree(prev, r.entries) {
		out.ID, out.Unchanged = prevMeta.ID, true
	} else {
		m := &Meta{Kind: "save", Root: root, Time: time.Now().UnixNano(), Msg: msg, Files: r.files, Bytes: r.bytes, Exclude: exclude}
		if err := s.writeSnap(m, r.entries); err != nil {
			return nil, err
		}
		out.ID = m.ID
	}
	out.Ms = time.Since(t0).Milliseconds()
	return out, nil
}

func (s *Store) latestSave(root string) ([]Entry, *Meta) {
	ms, _ := s.snaps(root)
	for _, m := range ms {
		if m.Kind == "save" {
			if es, err := s.readEntries(m); err == nil {
				return es, m
			}
		}
	}
	return nil, nil
}

func same(a, b *Entry) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case kindFile:
		return a.Hash == b.Hash && a.Mode == b.Mode
	case kindDir:
		return a.Mode == b.Mode
	case kindLink:
		return a.Link == b.Link
	}
	return true
}

func sameTree(a, b []Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Path != b[i].Path || !same(&a[i], &b[i]) {
			return false
		}
	}
	return true
}

// resolve picks a snapshot and the part of it to work on. Without an id it is
// the most recent snapshot of the wanted kind covering the path.
func (s *Store) resolve(p, id, kind string) (*Meta, string, error) {
	var abs string
	var err error
	if p != "" || id == "" {
		if p == "" {
			p = "."
		}
		if abs, err = absPath(p); err != nil {
			return nil, "", err
		}
	}
	var m *Meta
	if id != "" {
		if m, err = s.byID(id); err != nil {
			return nil, "", err
		}
	} else {
		ms, err := s.snaps(ancestors(abs)...)
		if err != nil {
			return nil, "", err
		}
		for _, c := range ms {
			if c.Kind != kind {
				continue
			}
			if c.Scope != "" {
				sc := filepath.Join(c.Root, c.Scope)
				if !within(abs, sc) && !within(sc, abs) {
					continue
				}
			}
			m = c
			break
		}
		if m == nil {
			if kind == "undo" {
				return nil, "", fail("not_found", "nothing to redo for "+abs, "redo only works after an undo")
			}
			return nil, "", fail("not_found", "no snapshot covers "+abs, "run `oops save` before making changes; `oops list` shows what is saved")
		}
	}
	scope := ""
	if abs != "" {
		rel, err := filepath.Rel(m.Root, abs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return nil, "", fail("bad_path", abs+" is outside snapshot "+m.ID+" ("+m.Root+")", "pass a path inside it, or no path")
		}
		if rel != "." {
			scope = rel
		}
	}
	// A partial snapshot knows nothing about files outside its scope.
	if m.Scope != "" && !within(scope, m.Scope) || m.Scope != "" && scope == "" {
		scope = m.Scope
	}
	return m, scope, nil
}

func inScope(es []Entry, scope string) []Entry {
	if scope == "" {
		return es
	}
	var out []Entry
	for _, e := range es {
		if within(e.Path, scope) {
			out = append(out, e)
		}
	}
	return out
}

type change struct{ old, now *Entry } // old nil: added; now nil: deleted

// compare lists differences, leaving out everything at or below a path that
// either side could not read: we cannot judge those, so we never act on them.
func compare(old, now []Entry) (ch []change, unknown []string) {
	blocked := map[string]bool{}
	for _, es := range [][]Entry{old, now} {
		for i := range es {
			if es[i].Kind == kindBlocked {
				blocked[es[i].Path] = true
			}
		}
	}
	isBlocked := func(p string) bool {
		if len(blocked) == 0 {
			return false
		}
		for ; p != "."; p = path.Dir(p) {
			if blocked[p] {
				return true
			}
		}
		return false
	}
	add := func(o, n *Entry) {
		p := ""
		if o != nil {
			p = o.Path
		} else {
			p = n.Path
		}
		if isBlocked(p) {
			unknown = append(unknown, p)
			return
		}
		ch = append(ch, change{o, n})
	}
	i, j := 0, 0
	for i < len(old) || j < len(now) {
		switch {
		case j == len(now) || i < len(old) && old[i].Path < now[j].Path:
			add(&old[i], nil)
			i++
		case i == len(old) || now[j].Path < old[i].Path:
			add(nil, &now[j])
			j++
		default:
			if !same(&old[i], &now[j]) {
				add(&old[i], &now[j])
			}
			i++
			j++
		}
	}
	return
}

type Changes struct {
	Total    int            `json:"total"`
	Deleted  []string       `json:"deleted,omitempty"`
	Modified []string       `json:"modified,omitempty"`
	Added    []string       `json:"added,omitempty"`
	Moved    [][2]string    `json:"moved,omitempty"`
	Counts   map[string]int `json:"counts,omitempty"`
	More     int            `json:"not_shown,omitempty"`
	Folders  map[string]int `json:"by_folder,omitempty"`
}

// summarize turns raw differences into something short enough to read: moves
// are detected by content, and folders are only named when they are empty.
func summarize(ch []change, limit int) Changes {
	parents := map[string]bool{}
	for _, c := range ch {
		for _, e := range []*Entry{c.old, c.now} {
			if e != nil {
				parents[path.Dir(e.Path)] = true
			}
		}
	}
	gone := map[[32]byte][]string{}
	for _, c := range ch {
		if c.now == nil && c.old.Kind == kindFile && c.old.Size > 0 {
			gone[c.old.Hash] = append(gone[c.old.Hash], c.old.Path)
		}
	}
	var r Changes
	movedFrom := map[string]bool{}
	name := func(e *Entry) string {
		if e.Kind == kindDir {
			return e.Path + "/"
		}
		return e.Path
	}
	for _, c := range ch {
		if c.old == nil && c.now.Kind == kindFile {
			if g := gone[c.now.Hash]; len(g) > 0 {
				r.Moved = append(r.Moved, [2]string{g[0], c.now.Path})
				movedFrom[g[0]] = true
				gone[c.now.Hash] = g[1:]
				continue
			}
		}
		switch {
		case c.old == nil:
			if c.now.Kind != kindDir || !parents[c.now.Path] {
				r.Added = append(r.Added, name(c.now))
			}
		case c.now != nil:
			r.Modified = append(r.Modified, name(c.now))
		}
	}
	for _, c := range ch {
		if c.now == nil && !movedFrom[c.old.Path] && (c.old.Kind != kindDir || !parents[c.old.Path]) {
			r.Deleted = append(r.Deleted, name(c.old))
		}
	}
	r.Total = len(r.Added) + len(r.Modified) + len(r.Deleted) + len(r.Moved)
	if limit > 0 && r.Total > limit {
		r.Counts = map[string]int{"deleted": len(r.Deleted), "modified": len(r.Modified), "added": len(r.Added), "moved": len(r.Moved)}
		all := map[string]int{}
		tally := func(ps []string) {
			for _, p := range ps {
				top, _, nested := strings.Cut(p, "/")
				if nested {
					top += "/"
				}
				all[top]++
			}
		}
		tally(r.Deleted)
		tally(r.Modified)
		tally(r.Added)
		for _, mv := range r.Moved {
			tally(mv[:1])
		}
		r.Folders = topN(all, 10)
		each := max(1, limit/4)
		r.Deleted, r.Modified, r.Added, r.Moved = head(r.Deleted, each), head(r.Modified, each), head(r.Added, each), head(r.Moved, each)
		r.More = r.Total - len(r.Deleted) - len(r.Modified) - len(r.Added) - len(r.Moved)
	}
	return r
}

func topN(m map[string]int, n int) map[string]int {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool { return m[ks[i]] > m[ks[j]] || m[ks[i]] == m[ks[j]] && ks[i] < ks[j] })
	out := map[string]int{}
	for _, k := range head(ks, n) {
		out[k] = m[k]
	}
	return out
}

func head[T any](s []T, n int) []T {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// neverThere catches mistyped paths, which would otherwise look like success.
func neverThere(m *Meta, scope string, old, now []Entry) error {
	if scope == "" || scope == m.Scope || len(old)+len(now) > 0 {
		return nil
	}
	return fail("not_found", scope+" does not exist now or in snapshot "+m.ID,
		"check the spelling; `oops diff "+m.Root+"` lists what changed")
}

type DiffResult struct {
	OK      bool   `json:"ok"`
	Since   string `json:"since"`
	Root    string `json:"root"`
	Scope   string `json:"scope,omitempty"`
	Changes `json:"changes"`
	Unknown []string `json:"could_not_check,omitempty"`
	Ms      int64    `json:"ms"`
}

func doDiff(p, id string, limit int) (*DiffResult, error) {
	t0 := time.Now()
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	m, scope, err := s.resolve(p, id, "save")
	if err != nil {
		return nil, err
	}
	old, err := s.readEntries(m)
	if err != nil {
		return nil, err
	}
	now := &scanResult{}
	if _, err := os.Lstat(m.Root); err == nil {
		if now, err = scan(m.Root, scanOpts{exclude: m.Exclude, scope: scope, prev: old}); err != nil {
			return nil, err
		}
	}
	was := inScope(old, scope)
	if err := neverThere(m, scope, was, now.entries); err != nil {
		return nil, err
	}
	ch, unknown := compare(was, now.entries)
	return &DiffResult{OK: true, Since: m.ID, Root: m.Root, Scope: scope, Changes: summarize(ch, limit),
		Unknown: head(unknown, 20), Ms: time.Since(t0).Milliseconds()}, nil
}

type UndoResult struct {
	OK       bool   `json:"ok"`
	Restored string `json:"restored_to"`
	Root     string `json:"root"`
	Scope    string `json:"scope,omitempty"`
	DryRun   bool   `json:"dry_run,omitempty"`
	Backup   string `json:"redo_id,omitempty"`
	Changes  `json:"reverted"`
	Failed   []string `json:"failed,omitempty"`
	FailedN  int      `json:"failed_total,omitempty"`
	Hint     string   `json:"hint,omitempty"`
	Ms       int64    `json:"ms"`
}

type undoOpts struct {
	path, id string
	redo     bool
	dry      bool
	keepNew  bool
	limit    int
	lim      Limits
}

func doUndo(o undoOpts) (*UndoResult, error) {
	t0 := time.Now()
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	kind := "save"
	if o.redo {
		kind = "undo"
	}
	m, scope, err := s.resolve(o.path, o.id, kind)
	if err != nil {
		return nil, err
	}
	target, err := s.readEntries(m)
	if err != nil {
		return nil, err
	}
	if err := checkParents(m.Root, scope); err != nil {
		return nil, err
	}
	prev, _ := s.latestSave(m.Root)
	so := scanOpts{exclude: m.Exclude, scope: scope, prev: prev, maxBytes: o.lim.Bytes, maxFiles: o.lim.Files}
	if !o.dry {
		so.store = s // everything about to be replaced is saved first
	}
	now := &scanResult{}
	if _, err := os.Lstat(m.Root); err == nil {
		if now, err = scan(m.Root, so); err != nil {
			return nil, err
		}
	}
	was := inScope(target, scope)
	if err := neverThere(m, scope, was, now.entries); err != nil {
		return nil, err
	}
	ch, unknown := compare(was, now.entries)
	if o.keepNew {
		kept := ch[:0]
		for _, c := range ch {
			if c.old != nil {
				kept = append(kept, c)
			}
		}
		ch = kept
	}
	r := &UndoResult{OK: true, Restored: m.ID, Root: m.Root, Scope: scope, DryRun: o.dry, Changes: summarize(ch, o.limit)}
	var failed []string
	for _, p := range unknown {
		failed = append(failed, p+": unreadable, left alone")
	}
	if !o.dry && len(ch) > 0 {
		// Refuse to start if the snapshot's contents are not all there.
		for _, c := range ch {
			if c.old != nil && c.old.Kind == kindFile && !s.has(c.old.Hash, c.old.Size) {
				return nil, fail("damaged", "saved copy of "+c.old.Path+" is missing or damaged; nothing was changed", "try another id from `oops list`")
			}
		}
		b := &Meta{Kind: "undo", Root: m.Root, Time: time.Now().UnixNano(), Msg: "before going back to " + m.ID,
			Files: now.files, Bytes: now.bytes, Scope: scope, Exclude: m.Exclude}
		if err := s.writeSnap(b, now.entries); err != nil {
			return nil, err
		}
		r.Backup = b.ID
		failed = append(failed, s.apply(m.Root, scope, target, ch)...)
	}
	if len(failed) > 0 {
		r.OK = false
		r.Failed, r.FailedN = head(failed, 20), len(failed)
		r.Hint = "everything else was restored; fix the listed paths and run the same undo again"
	}
	r.Ms = time.Since(t0).Milliseconds()
	return r, nil
}

// checkParents makes sure the way down to the scope is made of real folders,
// so that restoring can never write through a symlink to somewhere else.
func checkParents(root, scope string) error {
	p := root
	parts := strings.Split(scope, "/")
	for i := 0; ; i++ {
		fi, err := os.Lstat(p)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fail("conflict", p+" is no longer a folder", "undo from a higher folder, or move it out of the way")
		}
		if i >= len(parts)-1 {
			return nil
		}
		p = filepath.Join(p, parts[i])
	}
}

func (s *Store) apply(root, scope string, target []Entry, ch []change) (failed []string) {
	var mu sync.Mutex
	bad := func(p string, err error) {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		mu.Lock()
		failed = append(failed, p+": "+err.Error())
		mu.Unlock()
	}
	full := func(p string) string { return filepath.Join(root, p) }
	dirs := map[string]*Entry{}
	for i := range target {
		if target[i].Kind == kindDir {
			dirs[target[i].Path] = &target[i]
		}
	}

	// Folders we may have to unlock, and the state to leave each one in.
	final := map[string]uint32{}
	unlock := func(p string) {
		if _, done := final[p]; done || p == "." {
			return
		}
		fi, err := os.Lstat(full(p))
		if err != nil || !fi.IsDir() {
			return
		}
		mode := fi.Sys().(*syscall.Stat_t).Mode & 07777
		if d := dirs[p]; d != nil {
			final[p] = d.Mode
		} else {
			final[p] = mode
		}
		if mode&0700 != 0700 {
			syscall.Chmod(full(p), mode|0700)
		}
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		bad(root, err)
		return
	}
	if scope != "" {
		var up []string
		for d := path.Dir(scope); d != "."; d = path.Dir(d) {
			up = append(up, d)
		}
		for i := len(up) - 1; i >= 0; i-- {
			if err := os.Mkdir(full(up[i]), 0700); err == nil && dirs[up[i]] != nil {
				final[up[i]] = dirs[up[i]].Mode
			}
		}
	}
	for _, c := range ch { // sorted, so parents come before children
		if c.now != nil {
			unlock(path.Dir(c.now.Path))
			if c.now.Kind == kindDir {
				unlock(c.now.Path)
			}
		} else {
			unlock(path.Dir(c.old.Path))
		}
	}

	// Skip anything that changed after the safety copy was taken.
	untouched := func(e *Entry) error {
		fi, err := os.Lstat(full(e.Path))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		n := statEntry(e.Path, fi)
		if n.Kind != e.Kind || e.Kind == kindFile && (n.Size != e.Size || n.Mtime != e.Mtime || n.Ino != e.Ino) {
			return errors.New("changed while undoing, left alone")
		}
		return nil
	}
	remove := func(e *Entry) {
		err := untouched(e)
		if err == nil {
			if e.Kind == kindDir {
				err = syscall.Rmdir(full(e.Path))
			} else {
				err = syscall.Unlink(full(e.Path))
			}
		}
		if err != nil && !os.IsNotExist(err) {
			bad(e.Path, err)
		}
	}

	// 1. Clear the way, deepest first.
	for i := len(ch) - 1; i >= 0; i-- {
		c := ch[i]
		if c.now != nil && (c.old == nil || c.old.Kind != c.now.Kind || c.old.Kind == kindLink) {
			remove(c.now)
		}
	}
	// 2. Folders, parents first.
	var files []change
	for _, c := range ch {
		if c.old == nil {
			continue
		}
		switch c.old.Kind {
		case kindDir:
			if err := os.Mkdir(full(c.old.Path), 0700); err != nil && !os.IsExist(err) {
				bad(c.old.Path, err)
				continue
			}
			final[c.old.Path] = c.old.Mode
		case kindLink:
			if err := os.Symlink(c.old.Link, full(c.old.Path)); err != nil {
				bad(c.old.Path, err)
			}
		case kindFile:
			files = append(files, c)
		}
	}
	// 3. File contents, in parallel.
	work := make(chan change)
	var wg sync.WaitGroup
	for w := 0; w < min(runtime.NumCPU(), len(files)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256<<10)
			for c := range work {
				var err error
				if c.now != nil && c.now.Kind == kindFile {
					err = untouched(c.now)
				}
				if err == nil {
					if c.now != nil && c.now.Kind == kindFile && c.now.Hash == c.old.Hash {
						err = syscall.Chmod(full(c.old.Path), c.old.Mode)
					} else {
						err = s.restore(c.old, full(c.old.Path), buf)
					}
				}
				if err != nil {
					bad(c.old.Path, err)
				}
			}
		}()
	}
	for _, c := range files {
		work <- c
	}
	close(work)
	wg.Wait()
	// 4. Folder permissions and dates last, deepest first.
	ps := make([]string, 0, len(final))
	for p := range final {
		ps = append(ps, p)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ps)))
	for _, p := range ps {
		if fi, err := os.Lstat(full(p)); err != nil || !fi.IsDir() {
			continue
		}
		if d := dirs[p]; d != nil {
			t := time.Unix(0, d.Mtime)
			os.Chtimes(full(p), t, t)
		}
		if err := syscall.Chmod(full(p), final[p]); err != nil {
			bad(p, err)
		}
	}
	sort.Strings(failed)
	return
}

// restore writes next to the destination and renames, so a crash can never
// leave a half-written file, and checks the content on the way through.
func (s *Store) restore(e *Entry, dst string, buf []byte) error {
	in, err := os.Open(s.objPath(e.Hash))
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := filepath.Join(filepath.Dir(dst), ".oops-"+randHex(6))
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	defer out.Close()
	h := sha256.New()
	if _, err = io.CopyBuffer(struct{ io.Writer }{io.MultiWriter(out, h)}, struct{ io.Reader }{in}, buf); err != nil {
		return err
	}
	if [32]byte(h.Sum(nil)) != e.Hash {
		return errors.New("saved copy is damaged")
	}
	if err = out.Close(); err != nil {
		return err
	}
	if err = syscall.Chmod(tmp, e.Mode); err != nil {
		return err
	}
	t := time.Unix(0, e.Mtime)
	if err = os.Chtimes(tmp, t, t); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

type ListItem struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	When  string `json:"when"`
	Root  string `json:"root"`
	Scope string `json:"scope,omitempty"`
	Msg   string `json:"msg,omitempty"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
}

type ListResult struct {
	OK    bool       `json:"ok"`
	Total int        `json:"total"`
	Snaps []ListItem `json:"snapshots"`
}

func doList(p string, limit int) (*ListResult, error) {
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	var roots []string
	if p != "" {
		abs, err := absPath(p)
		if err != nil {
			return nil, err
		}
		roots = ancestors(abs)
	}
	ms, err := s.snaps(roots...)
	if err != nil {
		return nil, err
	}
	r := &ListResult{OK: true, Total: len(ms), Snaps: []ListItem{}}
	if limit > 0 {
		ms = head(ms, limit)
	}
	for _, m := range ms {
		r.Snaps = append(r.Snaps, ListItem{m.ID, m.Kind, time.Unix(0, m.Time).Format(time.RFC3339), m.Root, m.Scope, m.Msg, m.Files, m.Bytes})
	}
	return r, nil
}

type CleanResult struct {
	OK      bool   `json:"ok"`
	DryRun  bool   `json:"dry_run,omitempty"`
	Dropped int    `json:"dropped"`
	Freed   int64  `json:"freed_bytes"`
	Hint    string `json:"hint,omitempty"`
}

func doClean(keep int, yes bool) (*CleanResult, error) {
	s, err := openStore(true)
	if err != nil {
		return nil, err
	}
	defer s.close()
	ms, err := s.snaps()
	if err != nil {
		return nil, err
	}
	r := &CleanResult{OK: true, DryRun: !yes}
	seen := map[string]int{}
	live := map[string]bool{}
	var drop []*Meta
	for _, m := range ms {
		if seen[m.Root]++; seen[m.Root] > keep {
			drop = append(drop, m)
			continue
		}
		es, err := s.readEntries(m)
		if err != nil {
			return nil, err // never delete contents while unsure what is in use
		}
		for i := range es {
			if es[i].Kind == kindFile {
				live[s.objPath(es[i].Hash)] = true
			}
		}
	}
	r.Dropped = len(drop)
	if yes {
		for _, m := range drop {
			if err := os.Remove(m.path); err != nil {
				return nil, err
			}
		}
	}
	err = filepath.WalkDir(filepath.Join(s.dir, "objects"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || live[p] {
			return err
		}
		if fi, err := d.Info(); err == nil {
			r.Freed += fi.Size()
		}
		if yes {
			return os.Remove(p)
		}
		return nil
	})
	if yes {
		old, _ := filepath.Glob(filepath.Join(s.dir, "tmp", "*"))
		for _, p := range old {
			os.Remove(p)
		}
	} else {
		r.Hint = "nothing deleted yet; add --yes to do it"
	}
	return r, err
}

func human(n int64) string {
	const u = "KMGTP"
	if n < 1000 {
		return fmt.Sprintf("%d B", n)
	}
	f, i := float64(n)/1000, 0
	for f >= 999.95 && i < len(u)-1 {
		f /= 1000
		i++
	}
	return fmt.Sprintf("%.1f %cB", f, u[i])
}

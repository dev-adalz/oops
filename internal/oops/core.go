package oops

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

type Limits struct {
	Bytes, Files int64
	KeepFree     int64 // disk space a snapshot must leave free
	Read         int64 // most to read in one go; set for automatic snapshots
}

type SaveResult struct {
	OK        bool     `json:"ok"`
	ID        string   `json:"id"`
	Root      string   `json:"root"`
	Scope     string   `json:"scope,omitempty"`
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
	return saveAs("save", p, msg, exclude, lim)
}

// place turns a path into the folder to anchor a snapshot at and the part of
// it to cover: a folder covers itself, a file is covered inside its folder, and
// something that does not exist yet is recorded as absent.
func place(abs string) (root, scope string) {
	if fi, err := os.Lstat(abs); err == nil && fi.IsDir() {
		return abs, ""
	}
	root = abs
	for {
		scope = filepath.Base(root)
		root = filepath.Dir(root)
		if fi, err := os.Stat(root); err == nil && fi.IsDir() || filepath.Dir(root) == root {
			return root, scope
		}
	}
}

func saveAs(kind, p, msg string, exclude []string, lim Limits) (*SaveResult, error) {
	t0 := time.Now()
	abs, err := absPath(p)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(abs); err != nil && kind == "save" {
		return nil, fail("not_found", "no such file or folder: "+abs, "check the path")
	}
	root, scope := place(abs)
	if !utf8.ValidString(root) || !utf8.ValidString(scope) {
		return nil, fail("bad_path", "the path is not valid UTF-8", "save the folder above it instead")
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
	if inside(abs, s.dir) {
		return nil, fail("bad_path", "that is oops's own storage", "pick another folder")
	}
	prev, prevMeta := s.latestSave(root, scope)
	r, err := scan(root, scanOpts{store: s, exclude: exclude, scope: scope, prev: prev, maxBytes: lim.Bytes, maxFiles: lim.Files, keepFree: lim.KeepFree, maxRead: lim.Read})
	if err != nil {
		return nil, err
	}
	out := &SaveResult{OK: true, Root: root, Scope: scope, Files: r.files, Bytes: r.bytes, Copied: r.newBytes,
		Blocked: head(r.blocked, 20), BlockedN: len(r.blocked)}
	// A repeated save reuses the last snapshot, but one the user or agent asked
	// for by name must not hide behind an automatic one.
	if msg == "" && prevMeta != nil && (kind == "auto" || prevMeta.Kind == "save") &&
		strings.Join(prevMeta.Exclude, "\x00") == strings.Join(exclude, "\x00") && sameTree(prev, r.entries) {
		out.ID, out.Unchanged = prevMeta.ID, true
		vaultSeal(prevMeta) // it may be older than the vault
	} else {
		m := &Meta{Kind: kind, Root: root, Scope: scope, Time: time.Now().UnixNano(), Msg: msg, Files: r.files, Bytes: r.bytes, Exclude: exclude}
		if err := s.writeSnap(m, r.entries); err != nil {
			return nil, err
		}
		out.ID = m.ID
	}
	out.Ms = time.Since(t0).Milliseconds()
	return out, nil
}

// latestSave finds the newest snapshot of exactly this place, whose hashes can
// be reused for files that have not changed.
func (s *Store) latestSave(root, scope string) ([]Entry, *Meta) {
	ms, _ := s.snaps(root)
	for _, m := range ms {
		if m.Kind != "undo" && m.Scope == scope {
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
		if kind == "undo" {
			m, err = s.lastUndo(abs)
		} else {
			m, err = s.baseline(abs)
		}
		if err != nil {
			return nil, "", err
		}
		if m == nil {
			if kind == "undo" {
				return nil, "", fail("not_found", "nothing to redo for "+abs, "redo only works after an undo")
			}
			hint := "run `oops save` before making changes; `oops find <name>` searches everything saved, `oops undo --session` covers whatever the last agent touched"
			if vaultPresent() {
				hint += "; if oops's storage was wiped, `oops recover` brings it back"
			}
			return nil, "", fail("not_found", "no snapshot covers "+abs, hint)
		}
	}
	scope := ""
	if abs != "" {
		if m.Kind == "undo" && inside(m.Root, abs) {
			abs = m.Root // redo everything that undo covered below here
		}
		rel, err := filepath.Rel(m.Root, abs)
		if err != nil || !inside(abs, m.Root) {
			return nil, "", fail("bad_path", abs+" is outside snapshot "+m.ID+" ("+m.Root+")", "pass a path inside it, or no path")
		}
		if rel != "." {
			scope = filepath.ToSlash(rel)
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
	if m.Sparse {
		return nil, fail("usage", "snapshot "+id+" only covers single files; it cannot be compared", "use `oops redo --dry-run`")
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
	group    string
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
	if m.Sparse {
		return s.applyStates(m, inScope(target, scope), o, t0)
	}
	prev, _ := s.latestSave(m.Root, m.Scope)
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
			Files: now.files, Bytes: now.bytes, Scope: scope, Exclude: m.Exclude, Group: o.group}
		if err := s.writeSnap(b, now.entries); err != nil {
			return nil, err
		}
		r.Backup = b.ID
		failed = append(failed, s.apply(m.Root, scope, target, ch, false)...)
	}
	if len(ch) == 0 && len(failed) == 0 {
		r.Hint = "already the same as this snapshot; if something is still missing, `oops find <name>` searches every snapshot"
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

func (s *Store) apply(root, scope string, target []Entry, ch []change, sparse bool) (failed []string) {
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
		mode := statEntry(p, fi).Mode
		if d := dirs[p]; d != nil {
			final[p] = d.Mode
		} else {
			final[p] = mode
		}
		if mode&0700 != 0700 {
			chmodRaw(full(p), mode|0700)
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
				err = removeDir(full(e.Path))
			} else {
				err = removeFile(full(e.Path))
			}
		}
		if err != nil && sparse && e.Kind == kindDir {
			if des, e2 := os.ReadDir(full(e.Path)); e2 == nil && len(des) > 0 {
				return // someone else's files are in there; keep the folder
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
						err = chmodRaw(full(c.old.Path), c.old.Mode)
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
		if err := chmodRaw(full(p), final[p]); err != nil {
			bad(p, err)
		}
	}
	sort.Strings(failed)
	return
}

// restore writes next to the destination and renames, so a crash can never
// leave a half-written file, and checks the content on the way through.
func (s *Store) restore(e *Entry, dst string, buf []byte) error {
	in, err := s.open(e.Hash)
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
	if err = chmodRaw(tmp, e.Mode); err != nil {
		return err
	}
	t := time.Unix(0, e.Mtime)
	if err = os.Chtimes(tmp, t, t); err != nil {
		return err
	}
	return replaceFile(tmp, dst)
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
		r.Snaps = append(r.Snaps, item(m))
	}
	return r, nil
}

func item(m *Meta) ListItem {
	return ListItem{m.ID, m.Kind, time.Unix(0, m.Time).Format(time.RFC3339), m.Root, m.Scope, m.Msg, m.Files, m.Bytes}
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

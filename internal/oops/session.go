package oops

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Every agent session has a journal, steps/<hash>.jsonl. Each tool call adds a
// "pre" and a "post" line naming snapshots of the places it could touch, which
// is how we can tell the agent's changes from the user's.
type Step struct {
	Session string   `json:"s"`
	ID      string   `json:"id"`
	Phase   string   `json:"p"`
	Time    int64    `json:"t"`
	Tool    string   `json:"tool,omitempty"`
	What    string   `json:"what,omitempty"`
	Snaps   []Target `json:"snaps"`
}

type Target struct {
	Root  string `json:"root"`
	Scope string `json:"scope,omitempty"`
	ID    string `json:"id"`
}

func (t Target) abs() string { return filepath.Join(t.Root, filepath.FromSlash(t.Scope)) }

func journalName(session string) string {
	h := sha256.Sum256([]byte(session))
	return hex.EncodeToString(h[:10]) + ".jsonl"
}

func (s *Store) addStep(st Step) error {
	js, err := json.Marshal(st)
	if err != nil {
		return err
	}
	name := journalName(st.Session)
	var f *os.File
	err = patiently(func() (err error) {
		f, err = os.OpenFile(filepath.Join(s.dir, "steps", name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		return
	})
	if err != nil {
		return err
	}
	_, err = f.Write(append(js, '\n'))
	if e := f.Close(); err == nil {
		err = e
	}
	vaultJournal(name)
	return err
}

func readJournal(p string) (out []Step) {
	b, _ := readOwn(p)
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<26)
	for sc.Scan() {
		var st Step
		if json.Unmarshal(sc.Bytes(), &st) == nil && st.Session != "" {
			out = append(out, st)
		}
	}
	return
}

// sessions returns every journal, most recently active first.
func (s *Store) sessions() (out [][]Step) {
	ps, _ := filepath.Glob(filepath.Join(s.dir, "steps", "*.jsonl"))
	for _, p := range ps {
		if j := readJournal(p); len(j) > 0 {
			out = append(out, j)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][len(out[i])-1].Time > out[j][len(out[j])-1].Time })
	return
}

// baseline picks what a plain undo or diff goes back to: the newest save someone
// asked for, or the start of the newest agent session, whichever is later.
// Automatic snapshots from the middle of a session are never picked, because by
// then the damage may already be done.
func (s *Store) baseline(abs string) (*Meta, error) {
	ms, err := s.snaps(ancestors(abs)...)
	if err != nil {
		return nil, err
	}
	byID := map[string]*Meta{}
	var best *Meta
	var when int64
	for _, m := range ms {
		byID[m.ID] = m
		if best == nil && m.Kind == "save" && inside(abs, filepath.Join(m.Root, m.Scope)) {
			best, when = m, m.Time
		}
	}
	for _, j := range s.sessions() {
		if j[0].Time < when && j[len(j)-1].Time < when {
			continue
		}
	find:
		for _, st := range j {
			for _, t := range st.Snaps {
				if inside(abs, t.abs()) {
					// If the start is gone, a later one could already
					// contain the damage, so do not guess.
					if m := byID[t.ID]; m != nil && st.Time > when {
						best, when = m, st.Time
					}
					break find
				}
			}
		}
	}
	return best, nil
}

func (s *Store) lastUndo(abs string) (*Meta, error) {
	ms, err := s.snaps()
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		at := filepath.Join(m.Root, m.Scope)
		if m.Kind == "undo" && (inside(abs, at) || inside(at, abs)) {
			return m, nil
		}
	}
	return nil, nil
}

// pickSession finds the newest session that covered path, or the newest of all.
func (s *Store) pickSession(id, abs string) ([]Step, error) {
	for _, j := range s.sessions() {
		if id != "" {
			if strings.HasPrefix(j[0].Session, id) {
				return j, nil
			}
			continue
		}
		if abs == "" {
			return j, nil
		}
		for _, st := range j {
			for _, t := range st.Snaps {
				if inside(abs, t.abs()) || inside(t.abs(), abs) {
					return j, nil
				}
			}
		}
	}
	return nil, fail("not_found", "no agent session is recorded here", "sessions are recorded once `oops setup claude` or `oops setup pi` is done; `oops list` shows other saves")
}

type SessionUndo struct {
	OK      bool          `json:"ok"`
	Session string        `json:"session"`
	Undone  []*UndoResult `json:"undone"`
	Kept    []string      `json:"kept_yours,omitempty"`
	KeptN   int           `json:"kept_yours_total,omitempty"`
	Hint    string        `json:"hint,omitempty"`
}

// undoSession puts back everything to how it was when the session started. With
// agentOnly it reverts just the agent's own changes and leaves alone any file
// the user edited as well.
func undoSession(session string, agentOnly bool, o undoOpts) (*SessionUndo, error) {
	t0 := time.Now()
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	abs := ""
	if o.path != "" {
		if abs, err = absPath(o.path); err != nil {
			return nil, err
		}
	}
	j, err := s.pickSession(session, abs)
	if err != nil {
		return nil, err
	}
	r := &SessionUndo{OK: true, Session: j[0].Session, Undone: []*UndoResult{}}
	if agentOnly {
		want, kept, err := s.agentStates(j, abs)
		if err != nil {
			return nil, err
		}
		r.Kept, r.KeptN = head(kept, 40), len(kept)
		if len(kept) > 0 {
			r.Hint = "files under kept_yours were changed by both you and the agent, so they were left alone; ask before reverting them with `oops undo <file>`"
		}
		o.group = randHex(4)
		for _, g := range splitByVolume(want) {
			u, err := s.applyStates(&Meta{ID: "before the agent's changes", Root: g.root}, g.entries, o, t0)
			if err != nil {
				return nil, err
			}
			r.Undone = append(r.Undone, u)
			r.OK = r.OK && u.OK
		}
		return r, nil
	}
	// First snapshot of each place. Places can overlap, so go from the latest
	// back to the earliest and let the earliest have the last word.
	seen := map[string]bool{}
	var first []Target
	for _, st := range j {
		for _, t := range st.Snaps {
			at := t.abs()
			if seen[at] || abs != "" && !inside(abs, at) && !inside(at, abs) {
				continue
			}
			covered := false
			for _, f := range first {
				covered = covered || inside(at, f.abs())
			}
			if seen[at] = true; !covered {
				if _, err := s.byID(t.ID); err != nil {
					return nil, fail("not_found", "the start of this session has been cleaned up", "`oops list` shows what is left")
				}
				first = append(first, t)
			}
		}
	}
	o.group = randHex(4)
	for i := len(first) - 1; i >= 0; i-- {
		p := o
		if p.id = first[i].ID; abs == "" || inside(first[i].abs(), abs) {
			p.path = first[i].abs()
		}
		u, err := doUndo(p)
		if err != nil {
			if asFail(err).Code == "not_found" {
				continue // was not there then and is not there now
			}
			return nil, err
		}
		if u.Total > 0 || !u.OK {
			r.Undone = append(r.Undone, u)
		}
		r.OK = r.OK && u.OK
	}
	return r, nil
}

type touched struct {
	first, last *Entry // nil: did not exist
	mine        bool   // someone other than the agent changed it too
}

func sameState(a, b *Entry) bool {
	if a == nil || b == nil {
		return a == b
	}
	return same(a, b)
}

// agentStates replays the journal. A path the agent changed goes back to how it
// was before the agent first touched it, provided nobody else changed it in
// between or since.
func (s *Store) agentStates(j []Step, abs string) (map[string]*Entry, []string, error) {
	cache := map[string][]Entry{}
	load := func(id string) ([]Entry, error) {
		if es, ok := cache[id]; ok {
			return es, nil
		}
		m, err := s.byID(id)
		if err != nil {
			return nil, fail("not_found", "part of this session has been cleaned up", "use `oops undo --session` or `oops list`")
		}
		es, err := s.readEntries(m)
		if len(cache) > 8 {
			clear(cache)
		}
		cache[id] = es
		return es, err
	}
	all := map[string]*touched{}
	for i, pre := range j {
		if pre.Phase != "pre" {
			continue
		}
		var post *Step
		sure := true
		for k := i + 1; k < len(j) && post == nil; k++ {
			if j[k].ID == pre.ID && j[k].Phase == "post" {
				post = &j[k]
			}
		}
		if post == nil { // interrupted: we cannot tell who did what until the next step
			sure = false
			if i+1 < len(j) {
				post = &j[i+1]
			}
		}
		for _, a := range pre.Snaps {
			bID := ""
			if post != nil {
				for _, b := range post.Snaps {
					if b.Root == a.Root && b.Scope == a.Scope {
						bID = b.ID
					}
				}
			}
			if bID == a.ID {
				continue
			}
			old, err := load(a.ID)
			if err != nil {
				return nil, nil, err
			}
			var now []Entry
			if bID != "" {
				if now, err = load(bID); err != nil {
					return nil, nil, err
				}
			} else {
				m, err := s.byID(a.ID)
				if err != nil {
					return nil, nil, err
				}
				r, err := scan(a.Root, scanOpts{scope: a.Scope, exclude: m.Exclude, prev: old})
				if err != nil {
					return nil, nil, err
				}
				now, sure = r.entries, false
			}
			ch, _ := compare(old, now)
			for _, c := range ch {
				rel := ""
				if c.old != nil {
					rel = c.old.Path
				} else {
					rel = c.now.Path
				}
				p := filepath.Join(a.Root, filepath.FromSlash(rel))
				if abs != "" && !inside(p, abs) {
					continue
				}
				t := all[p]
				if t == nil {
					t = &touched{first: c.old}
					all[p] = t
				} else if !sameState(t.last, c.old) && !sameState(t.last, c.now) {
					t.mine = true
				}
				t.last = c.now
				t.mine = t.mine || !sure
			}
		}
	}
	want := map[string]*Entry{}
	var kept []string
	ps := make([]string, 0, len(all))
	for p := range all {
		ps = append(ps, p)
	}
	sort.Strings(ps)
	cur, err := currentStates("", ps, nil)
	if err != nil {
		return nil, nil, err
	}
	for i, p := range ps {
		t, now := all[p], cur[i]
		switch {
		case sameState(now, t.first):
		case t.mine || !sameState(now, t.last):
			kept = append(kept, p)
		default:
			want[p] = t.first
		}
	}
	return want, kept, nil
}

type volume struct {
	root    string
	entries []Entry
}

// splitByVolume rewrites absolute paths relative to their common folder.
func splitByVolume(want map[string]*Entry) (out []volume) {
	groups := map[string][]string{}
	for p := range want {
		v := filepath.VolumeName(p)
		groups[v] = append(groups[v], p)
	}
	for _, ps := range groups {
		sort.Strings(ps)
		root := filepath.Dir(ps[0])
		for _, p := range ps {
			for !inside(p, root) || p == root {
				root = filepath.Dir(root)
			}
		}
		v := volume{root: root}
		for _, p := range ps {
			rel, _ := filepath.Rel(root, p)
			e := Entry{Kind: kindAbsent}
			if want[p] != nil {
				e = *want[p]
			}
			e.Path = filepath.ToSlash(rel)
			v.entries = append(v.entries, e)
		}
		sort.Slice(v.entries, func(i, j int) bool { return v.entries[i].Path < v.entries[j].Path })
		out = append(out, v)
	}
	return
}

// currentStates looks at individual paths, copying contents when given a store.
func currentStates(root string, rels []string, s *Store) ([]*Entry, error) {
	out := make([]*Entry, len(rels))
	errs := make([]error, len(rels))
	started := time.Now().UnixNano()
	var wg sync.WaitGroup
	next := make(chan int)
	for w := 0; w < min(runtime.NumCPU(), len(rels)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256<<10)
			for i := range next {
				full := filepath.Join(root, filepath.FromSlash(rels[i]))
				fi, err := os.Lstat(full)
				if err != nil {
					continue // absent, or below something that is now a file
				}
				e := statEntry(rels[i], fi)
				if e.Kind == kindLink {
					e.Link, _ = os.Readlink(full)
				}
				if e.Kind == kindFile {
					if _, errs[i] = capture(root, &e, s, buf, started); e.Kind == 0 {
						continue
					}
				}
				out[i] = &e
			}
		}()
	}
	for i := range rels {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// applyStates sets individual paths to the given states and nothing else.
func (s *Store) applyStates(m *Meta, want []Entry, o undoOpts, t0 time.Time) (*UndoResult, error) {
	rels := make([]string, len(want))
	planned := map[string]bool{}
	for i := range want {
		rels[i] = want[i].Path
		planned[want[i].Path] = true
	}
	var st *Store
	if !o.dry {
		st = s
	}
	cur, err := currentStates(m.Root, rels, st)
	if err != nil {
		return nil, err
	}
	var ch []change
	var backup []Entry
	var failed []string
	checked := map[string]bool{}
	redirected := func(p string) bool { // is some folder on the way really a symlink?
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if planned[d] {
				continue
			}
			bad, ok := checked[d]
			if !ok {
				fi, err := os.Lstat(filepath.Join(m.Root, d))
				bad = err == nil && !fi.IsDir()
				checked[d] = bad
			}
			if bad {
				return true
			}
		}
		return false
	}
	for i := range want {
		w, now := &want[i], cur[i]
		if w.Kind == kindAbsent {
			w = nil
		}
		if o.keepNew && w == nil || sameState(w, now) {
			continue
		}
		if now != nil && now.Kind == kindBlocked || w != nil && w.Kind == kindBlocked || redirected(rels[i]) {
			failed = append(failed, rels[i]+": cannot be backed up safely, left alone")
			continue
		}
		if w != nil && w.Kind == kindFile && !s.has(w.Hash, w.Size) {
			return nil, fail("damaged", "saved copy of "+w.Path+" is missing or damaged; nothing was changed", "try another id from `oops list`")
		}
		ch = append(ch, change{w, now})
		b := Entry{Path: rels[i], Kind: kindAbsent}
		if now != nil {
			b = *now
		}
		backup = append(backup, b)
	}
	r := &UndoResult{OK: true, Restored: m.ID, Root: m.Root, DryRun: o.dry, Changes: summarize(ch, o.limit)}
	if !o.dry && len(ch) > 0 {
		b := &Meta{Kind: "undo", Sparse: true, Root: m.Root, Time: time.Now().UnixNano(), Msg: "before going back to " + m.ID, Files: len(backup), Group: o.group}
		if err := s.writeSnap(b, backup); err != nil {
			return nil, err
		}
		r.Backup = b.ID
		var dirs []Entry
		for _, c := range ch {
			if c.old != nil {
				dirs = append(dirs, *c.old)
			}
		}
		failed = append(failed, s.apply(m.Root, "", dirs, ch, true)...)
	}
	if len(failed) > 0 {
		r.OK, r.Failed, r.FailedN = false, head(failed, 20), len(failed)
		r.Hint = "everything else was restored"
	}
	r.Ms = time.Since(t0).Milliseconds()
	return r, nil
}

// redoGroup reverses an undo that touched several folders.
func redoGroup(o undoOpts) (any, error) {
	if o.id != "" {
		return doUndo(o)
	}
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	m, _, err := s.resolve(o.path, "", "undo")
	if err != nil {
		return nil, err
	}
	if m.Group == "" {
		return doUndo(o)
	}
	ms, err := s.snaps()
	if err != nil {
		return nil, err
	}
	o.path, o.group = "", randHex(4)
	out := &SessionUndo{OK: true, Undone: []*UndoResult{}}
	for _, x := range ms { // newest first: exactly the reverse of how it was undone
		if x.Group == m.Group {
			o.id = x.ID
			u, err := doUndo(o)
			if err != nil {
				return nil, err
			}
			out.Undone = append(out.Undone, u)
			out.OK = out.OK && u.OK
		}
	}
	return out, nil
}

type Found struct {
	Path   string `json:"path"`
	ID     string `json:"id"`
	When   string `json:"last_saved"`
	Size   int64  `json:"size"`
	Exists bool   `json:"exists_now"`
}

type FindResult struct {
	OK    bool    `json:"ok"`
	Total int     `json:"total"`
	Files []Found `json:"files"`
	Hint  string  `json:"hint,omitempty"`
}

// doFind searches every snapshot for a file or folder by name and reports the
// newest snapshot that still has it. Missing ones come first.
func doFind(q string, limit int) (*FindResult, error) {
	if q == "" {
		return nil, fail("usage", "find needs part of a file name", "for example: oops find beach.jpg")
	}
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	ms, err := s.snaps()
	if err != nil {
		return nil, err
	}
	q = strings.ToLower(q)
	glob := strings.ContainsAny(q, "*?[")
	if _, err := path.Match(q, ""); err != nil {
		return nil, fail("usage", "bad pattern", "use a plain name, or * and ?")
	}
	match := func(p string) bool {
		p = strings.ToLower(p)
		if !strings.Contains(q, "/") {
			p = path.Base(p)
		}
		if glob {
			ok, _ := path.Match(q, p)
			return ok
		}
		return strings.Contains(p, q)
	}
	hits := make([][]Entry, len(ms))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, m := range ms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			es, _ := s.readEntries(m)
			for _, e := range es {
				if (e.Kind == kindFile || e.Kind == kindDir) && match(e.Path) {
					e.Path = strings.Clone(e.Path) // do not pin the whole manifest
					hits[i] = append(hits[i], e)
				}
			}
		}()
	}
	wg.Wait()
	r := &FindResult{OK: true, Files: []Found{}}
	seen := map[string]bool{}
	for i, m := range ms {
		for _, e := range hits[i] {
			p := filepath.Join(m.Root, filepath.FromSlash(e.Path))
			if seen[p] {
				continue
			}
			seen[p] = true
			_, err := os.Lstat(p)
			r.Files = append(r.Files, Found{p, m.ID, time.Unix(0, m.Time).Format(time.RFC3339), e.Size, err == nil})
		}
	}
	sort.SliceStable(r.Files, func(i, j int) bool { return !r.Files[i].Exists && r.Files[j].Exists })
	r.Total = len(r.Files)
	if limit > 0 {
		r.Files = head(r.Files, limit)
	}
	if r.Total > 0 {
		r.Hint = "bring one back with: oops undo <path> --id <id>"
	} else {
		r.Hint = "nothing saved has that name; try a shorter part of it"
	}
	return r, nil
}

// Protected folders are saved around every agent step wherever it is working.
func protectedFile() string { return filepath.Join(storePath(), "protected.json") }

func protectedList() (out []string) {
	b, _ := readOwn(protectedFile())
	json.Unmarshal(b, &out)
	return
}

type ProtectResult struct {
	OK        bool        `json:"ok"`
	Protected []string    `json:"protected"`
	Saved     *SaveResult `json:"saved,omitempty"`
}

func doProtect(p string, remove bool, lim Limits) (*ProtectResult, error) {
	r := &ProtectResult{OK: true}
	list := protectedList()
	if p != "" {
		abs, err := absPath(p)
		if err != nil {
			return nil, err
		}
		kept := []string{}
		for _, x := range list {
			if x != abs {
				kept = append(kept, x)
			}
		}
		if remove {
			if len(kept) == len(list) {
				return nil, fail("not_found", abs+" is not protected", "`oops protect` shows the list")
			}
		} else {
			if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
				return nil, fail("not_a_folder", abs+" is not a folder", "protect a folder")
			}
			// The first copy happens now, so later steps stay quick.
			if r.Saved, err = saveAs("save", abs, "", nil, lim); err != nil {
				return nil, err
			}
			kept = append(kept, abs)
		}
		list = kept
		js, _ := json.MarshalIndent(list, "", "  ")
		tmp := protectedFile() + "." + randHex(4)
		if err := os.WriteFile(tmp, js, 0600); err != nil {
			return nil, err
		}
		if err := patiently(func() error { return os.Rename(tmp, protectedFile()) }); err != nil {
			return nil, err
		}
	}
	r.Protected = append([]string{}, list...)
	return r, nil
}

// ---- cleaning up ----

type CleanResult struct {
	OK      bool   `json:"ok"`
	DryRun  bool   `json:"dry_run,omitempty"`
	Dropped int    `json:"dropped"`
	Kept    int    `json:"kept"`
	Freed   int64  `json:"freed_bytes"`
	Size    int64  `json:"store_bytes"`
	Hint    string `json:"hint,omitempty"`
}

const day = 24 * time.Hour

func maxStore() int64 {
	if n, err := parseSize(os.Getenv("OOPS_MAX_STORE")); err == nil {
		return n
	}
	return 50e9
}

// surplus decides what can go. Everything from the last day stays; asked-for
// saves and session starts stay 30 days; beyond that one a day for 30 days, one
// a week for a year. The newest snapshot of each place always stays.
func surplus(ms []*Meta, starts map[string]bool, now time.Time) map[string]bool {
	drop := map[string]bool{}
	newest, slot := map[string]bool{}, map[string]bool{}
	for _, m := range ms { // newest first
		at := m.Root + "\x00" + m.Scope
		age := now.Sub(time.Unix(0, m.Time))
		if m.Kind != "undo" && !newest[at] {
			newest[at] = true
			continue
		}
		if age < day || age < 30*day && (m.Kind != "auto" || starts[m.ID]) {
			continue
		}
		t := time.Unix(0, m.Time).UTC()
		k := at + t.Format("\x002006-01-02")
		if age > 30*day {
			y, w := t.ISOWeek()
			k = fmt.Sprintf("%s\x00%dw%d", at, y, w)
		}
		if age > 365*day || m.Kind == "undo" || slot[k] {
			drop[m.ID] = true
		}
		slot[k] = true
	}
	return drop
}

// doClean applies the schedule, or keeps the newest `keep` per folder if >= 0.
func doClean(keep int, yes, wait bool) (*CleanResult, error) {
	s, err := openStoreWait(true, wait)
	if err != nil {
		return nil, err
	}
	defer s.close()
	ms, err := s.snaps()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	starts := map[string]bool{}
	for _, j := range s.sessions() {
		seen := map[string]bool{}
		for _, st := range j {
			for _, t := range st.Snaps {
				if !seen[t.abs()] {
					seen[t.abs()], starts[t.ID] = true, true
				}
			}
		}
	}
	drop := map[string]bool{}
	if keep >= 0 {
		n := map[string]int{}
		for _, m := range ms {
			at := m.Root + "\x00" + m.Scope
			if n[at]++; n[at] > keep {
				drop[m.ID] = true
			}
		}
	} else {
		drop = surplus(ms, starts, now)
	}
	// Count users of each object so the size cap can be applied oldest first.
	uses, size := map[[32]byte]int{}, map[[32]byte]int64{}
	lists := map[[32]byte][]part{} // files stored in parts
	partUses := map[[32]byte]int{}
	per := map[string][][32]byte{}
	newest := map[string]bool{}
	pinned := map[string]bool{}
	for _, m := range ms {
		at := m.Root + "\x00" + m.Scope
		if m.Kind != "undo" && !newest[at] {
			newest[at], pinned[m.ID] = true, true
		}
		if drop[m.ID] {
			continue
		}
		es, err := s.readEntries(m)
		if err != nil {
			return nil, err // never delete contents while unsure what is in use
		}
		mineSeen := map[[32]byte]bool{}
		for i := range es {
			if h := es[i].Hash; es[i].Kind == kindFile && !mineSeen[h] {
				mineSeen[h] = true
				uses[h]++
				size[h] = es[i].Size
				per[m.ID] = append(per[m.ID], h)
			}
		}
	}
	r := &CleanResult{OK: true, DryRun: !yes}
	for h := range uses {
		if sizeIs(s.objPath(h), size[h]) {
			r.Size += size[h]
			continue
		}
		ps, _, err := s.readParts(h)
		if os.IsNotExist(err) || err == errBadList {
			r.Size += size[h]
			continue
		}
		if err != nil {
			return nil, err // as above
		}
		lists[h] = ps
		for _, p := range ps {
			if partUses[p.hash]++; partUses[p.hash] == 1 {
				r.Size += p.size
			}
		}
	}
	if keep < 0 {
		for i := len(ms) - 1; i >= 0 && r.Size > maxStore(); i-- {
			m := ms[i]
			if drop[m.ID] || pinned[m.ID] || now.Sub(time.Unix(0, m.Time)) < day {
				continue
			}
			drop[m.ID] = true
			for _, h := range per[m.ID] {
				if uses[h]--; uses[h] == 0 {
					delete(uses, h)
					ps, inParts := lists[h]
					if !inParts {
						r.Size -= size[h]
					}
					for _, p := range ps {
						if partUses[p.hash]--; partUses[p.hash] == 0 {
							delete(partUses, p.hash)
							r.Size -= p.size
						}
					}
				}
			}
		}
	}
	live := make(map[string]bool, len(uses))
	for h := range uses {
		live[s.objPath(h)] = true
		if _, ok := lists[h]; ok {
			live[s.bigPath(h)] = true
		}
	}
	for h := range partUses {
		live[s.partPath(h)] = true
	}
	r.Dropped = len(drop)
	r.Kept = len(ms) - len(drop)
	if yes {
		for _, m := range ms {
			if drop[m.ID] {
				if err := os.Remove(m.path); err != nil {
					return nil, err
				}
			}
		}
		js, _ := filepath.Glob(filepath.Join(s.dir, "steps", "*"))
		for _, p := range js {
			if fi, err := os.Stat(p); err == nil && now.Sub(fi.ModTime()) > 60*day {
				os.Remove(p)
			}
		}
	}
	sweep := func(p string, d os.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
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
	}
	for _, kind := range []string{"objects", "big", "parts"} { // lists before what they list
		if err = filepath.WalkDir(filepath.Join(s.dir, kind), sweep); err != nil {
			break
		}
	}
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

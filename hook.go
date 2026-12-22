package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type hookIn struct {
	Session string          `json:"session_id"`
	Event   string          `json:"hook_event_name"`
	Cwd     string          `json:"cwd"`
	Tool    string          `json:"tool_name"`
	UseID   string          `json:"tool_use_id"`
	Input   json.RawMessage `json:"tool_input"`
}

// Reading is limited too because Claude Code gives up on a hook after two minutes.
var hookLimits = Limits{Bytes: 2e9, Files: 200_000, Read: 10e9}

// minFree is what automatic snapshots leave on the disk. They run unattended, so
// without it a long session on big, changing files could fill the disk.
func minFree() int64 {
	if n, err := parseSize(os.Getenv("OOPS_MIN_FREE")); err == nil {
		return n
	}
	return 5e9
}

// runHook is called by Claude Code around each tool call. It never fails the
// call. If a command that deletes or overwrites names something that could not
// be backed up, it asks the user first.
func runHook(in io.Reader, out io.Writer) {
	var h hookIn
	if err := json.NewDecoder(in).Decode(&h); err != nil || h.Cwd == "" {
		writeJSON(out, map[string]string{"systemMessage": "oops: could not understand the hook input, so nothing was backed up"})
		return
	}
	if h.Session == "" {
		h.Session = "unknown"
	}
	var in2 map[string]any
	json.Unmarshal(h.Input, &in2)
	cmd, _ := in2["command"].(string)
	shell := h.Tool == "Bash" || h.Tool == "PowerShell"
	if shell && harmless(cmd) {
		return
	}
	s, err := openStore(false)
	if err != nil {
		writeJSON(out, map[string]string{"systemMessage": "oops: no backup, " + err.Error()})
		return
	}
	defer s.close()
	st := Step{Session: h.Session, ID: h.UseID, Phase: "pre", Tool: h.Tool, What: brief(cmd, in2)}
	if h.Event == "PostToolUse" || h.Event == "PostToolUseFailure" {
		st.Phase = "post"
		j := readJournal(filepath.Join(s.dir, "steps", journalName(h.Session)))
		for i := len(j) - 1; i >= 0; i-- {
			if j[i].ID == h.UseID && j[i].Phase == "pre" {
				var ps []string
				for _, t := range j[i].Snaps {
					ps = append(ps, t.abs())
				}
				var failed map[string]error
				st.Snaps, failed = saveTargets(ps, j[i].Snaps)
				st.Time = time.Now().UnixNano()
				if err := s.addStep(st); err != nil {
					failed[h.Cwd] = err
				}
				var notes []string
				for p, err := range failed {
					notes = append(notes, "could not record what this step did in "+p+" ("+err.Error()+"); the copy from before it is safe")
				}
				if n := firstTime(s, h.Session, notes); len(n) > 0 {
					writeJSON(out, map[string]string{"systemMessage": "oops: " + strings.Join(n, "\n")})
				}
				break
			}
		}
		autoTidy(s)
		return
	}

	home, _ := os.UserHomeDir()
	home = realPath(home)
	cwd := realPath(h.Cwd)
	var ps []string
	named := map[string]bool{}
	ps = append(ps, protectedList()...)
	inHome := inside(home, cwd)
	if !inHome {
		ps = append(ps, cwd)
	}
	var mentioned []string
	unclear := false
	if shell {
		mentioned, unclear = pathsIn(cmd, cwd, home)
	} else {
		mentioned = stringsIn(in2)
	}
	risky := !shell || destructive(cmd)
	var tooWide []string
	for _, p := range mentioned {
		p = realParent(p)
		if skipPath(p) {
			continue
		}
		if inside(home, p) { // the whole home folder or more
			tooWide = append(tooWide, p)
			continue
		}
		named[p] = true
		ps = append(ps, p)
	}
	ps = outermost(ps)
	var failed map[string]error
	// Taken before copying starts, so this is never later than the snapshots.
	st.Time = time.Now().UnixNano()
	st.Snaps, failed = saveTargets(ps, nil)
	if risky {
		// A folder that could not be saved may hold exactly what the command
		// names. Try that alone, so it is either saved or asked about.
		var inner []string
		for p := range named {
			for q := range failed {
				if p != q && inside(p, q) {
					inner = append(inner, p)
					break
				}
			}
		}
		snaps, f := saveTargets(outermost(inner), nil)
		st.Snaps = append(st.Snaps, snaps...)
		for p, err := range f {
			failed[p] = err
		}
	}
	if err := s.addStep(st); err != nil {
		failed[cwd] = err
	}

	var danger, notes []string
	if risky {
		for _, p := range tooWide {
			danger = append(danger, p+" (too large to back up)")
		}
	}
	for p, err := range failed {
		if risky && named[p] {
			danger = append(danger, p+" ("+err.Error()+")")
		} else {
			notes = append(notes, "could not back up "+p+": "+err.Error())
		}
	}
	if inHome {
		notes = append(notes, "working in your home folder, so only protected folders and paths named in commands are backed up. Add important ones with: oops protect ~/Documents")
	}
	if unclear && risky && inHome {
		notes = append(notes, "a command deletes or overwrites something oops could not work out in advance")
	}
	resp := map[string]any{}
	if len(danger) > 0 {
		resp["hookSpecificOutput"] = map[string]string{"hookEventName": "PreToolUse", "permissionDecision": "ask",
			"permissionDecisionReason": "oops cannot undo this step. Not backed up: " + strings.Join(head(danger, 5), "; ")}
	}
	if n := firstTime(s, h.Session, notes); len(n) > 0 {
		resp["systemMessage"] = "oops: " + strings.Join(n, "\n")
	}
	if len(resp) > 0 {
		writeJSON(out, resp)
	}
}

// firstTime drops notes this session has already seen.
func firstTime(s *Store, session string, notes []string) (out []string) {
	if len(notes) == 0 {
		return
	}
	p := filepath.Join(s.dir, "steps", strings.TrimSuffix(journalName(session), ".jsonl")+".notes")
	old, _ := os.ReadFile(p)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return notes
	}
	defer f.Close()
	for _, n := range notes {
		if !strings.Contains(string(old), n+"\n") {
			out = append(out, n)
			f.WriteString(n + "\n")
		}
	}
	return
}

func saveTargets(ps []string, as []Target) (out []Target, failed map[string]error) {
	failed = map[string]error{}
	prot := map[string]bool{}
	for _, p := range protectedList() {
		prot[p] = true
	}
	res := make([]*Target, len(ps))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, p := range ps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			lim := hookLimits
			if prot[p] {
				lim = Limits{Bytes: defaultMaxBytes, Files: defaultMaxFiles}
			}
			lim.KeepFree = minFree()
			var r *SaveResult
			var err error
			if as != nil {
				r, err = saveSame(as[i], lim)
			} else {
				r, err = saveAs("auto", p, "", nil, lim)
			}
			if err != nil {
				mu.Lock()
				failed[p] = err
				mu.Unlock()
				return
			}
			res[i] = &Target{r.Root, r.Scope, r.ID}
		}()
	}
	wg.Wait()
	for _, t := range res {
		if t != nil {
			out = append(out, *t)
		}
	}
	return
}

// saveSame snapshots the same place as before even if it is now something else
// (a folder that was deleted, a file that became a folder).
func saveSame(t Target, lim Limits) (*SaveResult, error) {
	s, err := openStore(false)
	if err != nil {
		return nil, err
	}
	defer s.close()
	prev, pm := s.latestSave(t.Root, t.Scope)
	r := &scanResult{}
	if _, err := os.Lstat(t.Root); err == nil {
		if r, err = scan(t.Root, scanOpts{store: s, scope: t.Scope, prev: prev, maxBytes: lim.Bytes, maxFiles: lim.Files, keepFree: lim.KeepFree, maxRead: lim.Read}); err != nil {
			return nil, err
		}
	}
	out := &SaveResult{Root: t.Root, Scope: t.Scope}
	if pm != nil && len(pm.Exclude) == 0 && sameTree(prev, r.entries) {
		out.ID = pm.ID
		vaultSeal(pm)
		return out, nil
	}
	m := &Meta{Kind: "auto", Root: t.Root, Scope: t.Scope, Time: time.Now().UnixNano(), Files: r.files, Bytes: r.bytes}
	err = s.writeSnap(m, r.entries)
	out.ID = m.ID
	return out, err
}

// realParent resolves symlinks above p but not p itself: `rm link` removes the
// link, not what it points at.
func realParent(p string) string {
	if filepath.Dir(p) == p {
		return p
	}
	return filepath.Join(realPath(filepath.Dir(p)), filepath.Base(p))
}

func skipPath(p string) bool {
	if runtime.GOOS != "windows" {
		for _, d := range []string{"/dev", "/proc", "/sys"} {
			if inside(p, d) {
				return true
			}
		}
	}
	if inside(p, storePath()) {
		return true
	}
	if _, err := os.Lstat(p); err != nil {
		root, _ := place(p)
		return !writable(root)
	}
	return !writable(p) && !writable(filepath.Dir(p)) // the agent cannot change it either
}

// outermost drops duplicates and anything already covered by a folder listed.
func outermost(ps []string) (out []string) {
	for i, p := range ps {
		covered := false
		for k, q := range ps {
			if k == i || p == q && k > i {
				continue
			}
			if fi, err := os.Lstat(q); inside(p, q) && (p == q || err == nil && fi.IsDir()) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	return
}

func brief(cmd string, in map[string]any) string {
	if cmd == "" {
		for _, k := range []string{"file_path", "notebook_path", "path"} {
			if v, ok := in[k].(string); ok {
				cmd = v
				break
			}
		}
	}
	cmd = strings.ToValidUTF8(strings.Join(strings.Fields(cmd), " "), "?")
	if r := []rune(cmd); len(r) > 160 {
		cmd = string(r[:160]) + "..."
	}
	return cmd
}

func stringsIn(v any) (out []string) {
	switch x := v.(type) {
	case string:
		if len(x) < 4096 && filepath.IsAbs(x) && !strings.ContainsAny(x, "\n\x00") {
			out = append(out, filepath.Clean(x))
		}
	case []any:
		for _, y := range x {
			out = append(out, stringsIn(y)...)
		}
	case map[string]any:
		for _, y := range x {
			out = append(out, stringsIn(y)...)
		}
	}
	return
}

// ---- reading shell commands ----
//
// This is a guess, not a shell. It decides which extra places to back up and
// which commands need no backup at all, so it leans towards backing up.

type word struct {
	text  string
	glob  bool
	fuzzy bool // contains something only the shell can work out
	sep   bool // ; | & newline ( )
	redir bool // > or >>
}

func split(cmd, home, cwd string) (out []word) {
	var b strings.Builder
	var w word
	started := false
	end := func() {
		if started {
			w.text = b.String()
			out = append(out, w)
		}
		b.Reset()
		w, started = word{}, false
	}
	variable := func(i int) int {
		for name, val := range map[string]string{"HOME": home, "PWD": cwd} {
			for _, f := range []string{"$" + name, "${" + name + "}"} {
				if strings.HasPrefix(cmd[i:], f) {
					if n := i + len(f); f[1] != '{' && n < len(cmd) && (cmd[n] == '_' || cmd[n] >= '0' && cmd[n] <= '9' || cmd[n]|32 >= 'a' && cmd[n]|32 <= 'z') {
						continue
					}
					b.WriteString(val)
					return len(f)
				}
			}
		}
		w.fuzzy = true
		b.WriteByte('$')
		return 1
	}
	for i := 0; i < len(cmd); {
		c := cmd[i]
		switch {
		case c == '\\' && i+1 < len(cmd) && runtime.GOOS != "windows":
			if cmd[i+1] != '\n' {
				b.WriteByte(cmd[i+1])
				started = true
			}
			i += 2
		case c == '\'':
			started = true
			for i++; i < len(cmd) && cmd[i] != '\''; i++ {
				b.WriteByte(cmd[i])
			}
			i++
		case c == '"':
			started = true
			for i++; i < len(cmd) && cmd[i] != '"'; {
				switch {
				case cmd[i] == '\\' && i+1 < len(cmd) && strings.IndexByte("\"\\$`", cmd[i+1]) >= 0:
					b.WriteByte(cmd[i+1])
					i += 2
				case cmd[i] == '$':
					i += variable(i)
				default:
					w.fuzzy = w.fuzzy || cmd[i] == '`'
					b.WriteByte(cmd[i])
					i++
				}
			}
			i++
		case c == '$':
			started = true
			i += variable(i)
		case c == '`':
			w.fuzzy, started = true, true
			i++
		case c == ' ' || c == '\t':
			end()
			i++
		case strings.IndexByte(";|&\n()", c) >= 0:
			end()
			out = append(out, word{sep: true, text: string(c)})
			i++
		case c == '>' || c == '<':
			end()
			if c == '>' {
				out = append(out, word{redir: true})
			}
			for i++; i < len(cmd) && strings.IndexByte(">|&", cmd[i]) >= 0; i++ {
			}
		case c == '~' && !started && (i+1 == len(cmd) || strings.IndexByte("/ \t;|&\n)", cmd[i+1]) >= 0):
			b.WriteString(home)
			started = true
			i++
		default:
			w.glob = w.glob || strings.IndexByte("*?[{", c) >= 0
			b.WriteByte(c)
			started = true
			i++
		}
	}
	end()
	return
}

// eachCommand calls f with the words of every simple command.
func eachCommand(ws []word, f func(ws []word)) {
	at := 0
	for i := 0; i <= len(ws); i++ {
		if i == len(ws) || ws[i].sep {
			if i > at {
				f(ws[at:i])
			}
			at = i + 1
		}
	}
}

var readOnly = map[string]bool{}

func init() {
	for _, w := range strings.Fields("ls cat head tail grep egrep fgrep wc stat du df pwd echo printf file which type whoami id date uname hostname true false sleep test [ cd diff cmp md5sum sha256sum realpath readlink dirname basename ps uptime free nproc tree cut tr printenv") {
		readOnly[w] = true
	}
}

func harmless(cmd string) bool {
	if cmd == "" || strings.ContainsAny(cmd, "`") || strings.Contains(cmd, "$(") || strings.Contains(cmd, "<(") {
		return false
	}
	ok, any := true, false
	ws := split(cmd, "/", "/")
	eachCommand(ws, func(c []word) {
		any = true
		name, args := c[0], c[1:]
		for i, w := range c {
			if w.redir && !(i+1 < len(c) && (c[i+1].text == "/dev/null" || c[i+1].text == "1" || c[i+1].text == "2")) {
				ok = false
			}
		}
		if name.text == "git" && len(args) > 0 {
			switch args[0].text {
			case "status", "log", "show", "rev-parse", "ls-files", "blame":
				for _, a := range args {
					ok = ok && !strings.HasPrefix(a.text, "--output")
				}
				return
			}
		}
		if name.text == "tree" {
			for _, a := range args {
				ok = ok && !strings.HasPrefix(a.text, "-o")
			}
		}
		ok = ok && !name.fuzzy && !name.redir && readOnly[name.text]
	})
	return ok && any
}

func destructive(cmd string) bool {
	found := false
	eachCommand(split(cmd, "/", "/"), func(c []word) {
		for i, w := range c {
			if w.redir {
				found = true
			}
			switch strings.ToLower(filepath.Base(w.text)) {
			case "rm", "rmdir", "shred", "dd", "truncate", "unlink", "mv", "remove-item", "move-item", "del", "rd", "erase":
				found = found || i == 0 || c[0].text != "echo"
			case "-delete", "--delete", "--delete-after", "clean", "--remove-source-files":
				found = true
			}
		}
	})
	return found
}

// pathsIn lists files and folders a command mentions, following `cd`.
func pathsIn(cmd, cwd, home string) (out []string, unclear bool) {
	dir := cwd
	resolve := func(t string) string {
		if !filepath.IsAbs(t) {
			t = filepath.Join(dir, t)
		}
		return filepath.Clean(t)
	}
	eachCommand(split(cmd, home, cwd), func(c []word) {
		if c[0].text == "cd" {
			if len(c) > 1 && !c[1].fuzzy {
				dir = resolve(c[1].text)
			} else if len(c) > 1 {
				unclear = true
			}
			return
		}
		for i, w := range c {
			afterRedir := i > 0 && c[i-1].redir
			if i == 0 || w.redir || w.text == "" || len(w.text) > 4096 || strings.ContainsAny(w.text, "\n\x00") {
				continue
			}
			t := w.text
			if strings.HasPrefix(t, "-") {
				_, v, ok := strings.Cut(t, "=") // --output=/path
				if !ok || !strings.ContainsAny(v, `/\`) {
					continue
				}
				t = v
			}
			if w.fuzzy {
				unclear = true
				// "$HOME/Pictures/$name": back up the part we do know.
				if k := strings.IndexByte(t, '$'); k > 0 && filepath.IsAbs(t[:k]) {
					out = append(out, filepath.Dir(t[:k]+"x"))
				}
				continue
			}
			p := resolve(t)
			if w.glob {
				ms, _ := filepath.Glob(p)
				if len(ms) > 20 || strings.Contains(t, "{") || strings.Contains(t, "**") {
					p = p[:strings.IndexAny(p, "*?[{")]
					out = append(out, filepath.Dir(p+"x"))
				} else {
					out = append(out, ms...)
				}
				continue
			}
			_, err := os.Lstat(p)
			// Things that do not exist yet matter only if they look like paths.
			if err == nil || afterRedir || filepath.IsAbs(t) || strings.ContainsAny(t, `/\`) && !strings.Contains(t, "://") && !strings.ContainsAny(t, " '\"()") {
				out = append(out, p)
			}
		}
	})
	return
}

// autoTidy starts a cleanup in the background at most once a day.
func autoTidy(s *Store) {
	if os.Getenv("OOPS_NO_TIDY") != "" {
		return
	}
	mark := filepath.Join(s.dir, "tidied")
	if fi, err := os.Stat(mark); err == nil && time.Since(fi.ModTime()) < day {
		return
	}
	if os.WriteFile(mark, []byte(fmt.Sprintln(time.Now().Format(time.RFC3339))), 0600) != nil {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	c := exec.Command(exe, "tidy")
	detach(c)
	if c.Start() == nil {
		c.Process.Release()
	}
}

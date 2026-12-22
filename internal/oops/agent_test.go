package oops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// agent plays the part of Claude Code: hook, action, hook.
type agent struct {
	t       *testing.T
	session string
	cwd     string
	n       int
}

func (a *agent) hook(event, tool, id string, in map[string]any) string {
	js, _ := json.Marshal(map[string]any{"session_id": a.session, "cwd": a.cwd, "hook_event_name": event, "tool_name": tool, "tool_use_id": id, "tool_input": in})
	var out bytes.Buffer
	runHook(bytes.NewReader(js), &out)
	return out.String()
}

func (a *agent) step(cmd string, do func()) string {
	a.n++
	id := fmt.Sprint("toolu_", a.n)
	in := map[string]any{"command": cmd}
	out := a.hook("PreToolUse", "Bash", id, in)
	do()
	if msg := a.hook("PostToolUse", "Bash", id, in); msg != "" {
		a.t.Errorf("after %q: %s", cmd, msg)
	}
	return out
}

func read(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

// Damage in step 1, noticed after step 3: a plain undo must still find it.
func TestUndoAfterLaterSteps(t *testing.T) {
	t.Parallel()
	d := realPath(t.TempDir())
	write(t, d+"/photos/a.jpg", "a")
	write(t, d+"/notes", "n")
	want := picture(t, d)
	a := &agent{t: t, session: "later-" + d, cwd: d}
	a.step("rm -rf photos", func() { os.RemoveAll(d + "/photos") })
	a.step("make thing", func() { write(t, d+"/thing", "1") })
	a.step("make notes", func() { write(t, d+"/notes", "changed") })
	undo(t, undoOpts{path: d})
	check(t, "tree", picture(t, d), want)

	// A save the user asks for afterwards becomes the new place to go back to.
	os.Remove(d + "/notes")
	save(t, d)
	write(t, d+"/extra", "x")
	undo(t, undoOpts{path: d})
	if read(d+"/notes") != "<missing>" || read(d+"/extra") != "<missing>" {
		t.Fatal("did not go back to the newer save")
	}
	r, err := doFind("a.jp", 10)
	must(t, err)
	if r.Total == 0 {
		t.Fatal("find found nothing")
	}
}

func TestAgentOnlyKeepsUserEdits(t *testing.T) {
	t.Parallel()
	d := realPath(t.TempDir())
	for _, f := range []string{"agent", "user", "both", "both-later", "dir/gone"} {
		write(t, d+"/"+f, "original")
	}
	a := &agent{t: t, session: "mine-" + d, cwd: d}
	a.step("x", func() {
		write(t, d+"/agent", "agent")
		write(t, d+"/both", "agent")
		write(t, d+"/both-later", "agent")
		write(t, d+"/new/by-agent", "agent")
		os.RemoveAll(d + "/dir")
	})
	write(t, d+"/user", "user")
	write(t, d+"/both", "user")
	write(t, d+"/new/by-user", "user")
	a.step("y", func() {
		write(t, d+"/agent", "agent again")
		write(t, d+"/both", "agent again")
	})
	write(t, d+"/both-later", "user")
	before := picture(t, d)

	r, err := undoSession("mine-"+d, true, undoOpts{lim: big, limit: 40})
	must(t, err)
	if !r.OK || !slices.Equal(r.Kept, []string{filepath.Join(d, "both"), filepath.Join(d, "both-later")}) {
		t.Fatalf("%+v", r)
	}
	for f, want := range map[string]string{"agent": "original", "user": "user", "both": "agent again", "both-later": "user",
		"dir/gone": "original", "new/by-agent": "<missing>", "new/by-user": "user"} {
		if got := read(d + "/" + f); got != want {
			t.Errorf("%s: got %q, want %q", f, got, want)
		}
	}
	_, err = redoGroup(undoOpts{path: d, lim: big, limit: 40})
	must(t, err)
	check(t, "redo", picture(t, d), before)
}

func TestInterruptedStepIsNotBlamedOnAnyone(t *testing.T) {
	t.Parallel()
	d := realPath(t.TempDir())
	write(t, d+"/x", "original")
	a := &agent{t: t, session: "cut-" + d, cwd: d}
	a.hook("PreToolUse", "Bash", "never-finished", map[string]any{"command": "python work.py"})
	write(t, d+"/x", "changed by someone")
	r, err := undoSession("cut-"+d, true, undoOpts{lim: big})
	must(t, err)
	if r.KeptN != 1 || read(d+"/x") != "changed by someone" {
		t.Fatalf("%+v", r)
	}
}

// The agent works in one folder and wrecks others.
func TestPlacesOutsideTheWorkingFolder(t *testing.T) {
	t.Parallel()
	work, other := realPath(t.TempDir()), realPath(t.TempDir())
	write(t, other+"/pics/a.jpg", "a")
	write(t, other+"/loose.txt", "loose")
	write(t, other+"/moved.txt", "moved")
	want := picture(t, other)
	a := &agent{t: t, session: "away-" + work, cwd: work}
	a.step("rm -rf '"+other+"/pics'", func() { os.RemoveAll(other + "/pics") })
	a.step("cd "+other+" && rm loose.txt", func() { os.Remove(other + "/loose.txt") })
	a.step("mv "+other+"/moved.txt "+work+"/m; echo hi > "+other+"/made/deep", func() {
		os.Rename(other+"/moved.txt", work+"/m")
		write(t, other+"/made/deep", "hi")
	})
	r, err := undoSession("away-"+work, false, undoOpts{lim: big, limit: 40})
	must(t, err)
	if !r.OK {
		t.Fatalf("%+v", r)
	}
	check(t, "other folder", picture(t, other), want)
	if read(work+"/m") != "<missing>" {
		t.Fatal("moved file still in the work folder")
	}
	_, err = redoGroup(undoOpts{path: other, lim: big})
	must(t, err)
	if read(work+"/m") != "moved" || read(other+"/loose.txt") != "<missing>" {
		t.Fatal("redo did not cover every folder")
	}
}

func TestHookAsksWhenItCannotHelp(t *testing.T) {
	home := realPath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	write(t, home+"/Pictures/a", "a")
	a := &agent{t: t, session: "ask" + home, cwd: home}
	if out := a.step("rm -rf ~", func() {}); !strings.Contains(out, `"permissionDecision":"ask"`) || !strings.Contains(out, "oops protect") {
		t.Fatal(out)
	}
	if out := a.step("rm -rf ~/Pictures", func() { os.RemoveAll(home + "/Pictures") }); out != "" {
		t.Fatal("should be quiet the second time: " + out)
	}
	r, err := undoSession("ask"+home, true, undoOpts{lim: big})
	must(t, err)
	if read(home+"/Pictures/a") != "a" {
		t.Fatalf("%+v", r)
	}
}

func TestAutomaticSnapshotsLeaveRoom(t *testing.T) {
	home := realPath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	work := home + "/work"
	write(t, work+"/a", "one")
	time.Sleep(50 * time.Millisecond) // files this fresh are always read again
	a := &agent{t: t, session: "room" + home, cwd: work}
	a.step("rm a", func() {})

	t.Setenv("OOPS_MIN_FREE", "1000000T") // more than any disk has
	if out := a.step("rm a", func() {}); out != "" {
		t.Fatal("nothing new to copy, so nothing to say: " + out)
	}
	write(t, work+"/a", "one, then two")
	in := map[string]any{"command": "./build.sh"}
	if out := a.hook("PreToolUse", "Bash", "b1", in); !strings.Contains(out, "almost full") || strings.Contains(out, `"ask"`) {
		t.Fatal("should warn, not ask: " + out)
	}
	if out := a.hook("PreToolUse", "Bash", "b2", in); out != "" {
		t.Fatal("should warn once: " + out)
	}
	in["command"] = "rm " + work + "/a"
	if out := a.hook("PreToolUse", "Bash", "b3", in); !strings.Contains(out, `"permissionDecision":"ask"`) {
		t.Fatal("should ask before deleting what it could not copy: " + out)
	}
	if r, err := doSave(work, "", nil, big); err != nil || r.Unchanged {
		t.Fatalf("a save the user asks for is not held back: %+v %v", r, err)
	}
}

// A working folder over the limit must not leave the file being deleted uncovered.
func TestNamedFileInAFolderTooBigToSave(t *testing.T) {
	old := hookLimits
	defer func() { hookLimits = old }()
	hookLimits.Bytes = 100
	home := realPath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	work := home + "/work"
	write(t, work+"/huge", strings.Repeat("x", 1000))
	write(t, work+"/small", "small")
	a := &agent{t: t, session: "narrow" + home, cwd: work}
	if out := a.step("rm small", func() { os.Remove(work + "/small") }); strings.Contains(out, `"ask"`) {
		t.Fatal("it can be saved, so there is nothing to ask: " + out)
	}
	_, err := undoSession("narrow"+home, true, undoOpts{lim: big})
	must(t, err)
	if read(work+"/small") != "small" {
		t.Fatal("not brought back")
	}
	if out := a.hook("PreToolUse", "Bash", "h", map[string]any{"command": "rm huge"}); !strings.Contains(out, `"permissionDecision":"ask"`) {
		t.Fatal("should ask: " + out)
	}
}

func TestProtect(t *testing.T) {
	t.Setenv("OOPS_HOME", filepath.Join(t.TempDir(), "store"))
	d, work := realPath(t.TempDir()), realPath(t.TempDir())
	write(t, d+"/x", "x")
	_, err := doProtect(d, false, big)
	must(t, err)
	a := &agent{t: t, session: "p", cwd: work}
	write(t, d+"/x", "newer")
	a.step("python mystery.py", func() { os.Remove(d + "/x") }) // never names the folder
	undo(t, undoOpts{path: d})
	if read(d+"/x") != "newer" {
		t.Fatal(read(d + "/x"))
	}
	r, err := doProtect(d, true, big)
	must(t, err)
	if len(r.Protected) != 0 {
		t.Fatal(r.Protected)
	}
}

func TestReadingCommands(t *testing.T) {
	t.Parallel()
	for cmd, want := range map[string]bool{
		"ls -la ~/x": true, "cat a | grep b": true, "git status && git log": true, "ls 2>/dev/null": true, "cd x && ls": true,
		"rm x": false, "ls; rm x": false, "echo a > b": false, "cat $(rm x)": false, "git checkout .": false, "ls | xargs rm": false,
		"find . -delete": false, "ls `rm x`": false, "": false, "ls &\nrm x": false, "tree -o x": false, "sort -o x y": false, "$X y": false,
	} {
		if harmless(cmd) != want {
			t.Errorf("harmless(%q) should be %v", cmd, want)
		}
	}
	for cmd, want := range map[string]bool{"rm x": true, "sudo rm x": true, "ls | xargs rm": true, "find . -delete": true, "git clean -fd": true,
		"echo a > b": true, "/bin/rm x": true, "python x.py": false, "npm test": false, "cp a b": false} {
		if destructive(cmd) != want {
			t.Errorf("destructive(%q) should be %v", cmd, want)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	for cmd, want := range map[string]string{
		`rm -rf ~/A "$HOME/B C" ../d`:    "/h/A /h/B C /w/d",
		"cd /q && rm x/y":                "/q/x/y",
		`rm "${HOME}/a'b" \ c/d`:         "/h/a'b",
		"cp --target=/z/k $HOMER/x":      "/z/k",
		`rm "$HOME/Pictures/$name"`:      "/h/Pictures",
		"curl https://x.test/a -o /o/f":  "/o/f",
		"echo hi >> out && rm '~/lit'":   "/w/s/out /w/s/~/lit",
		"sed -i 's/a/b/' /e/f; X=1 y /g": "/w/s/s/a/b /e/f /w/s/y /g",
	} {
		got, _ := pathsIn(cmd, "/w/s", "/h")
		if strings.Contains(cmd, "sed") {
			if !slices.Contains(got, "/e/f") || !slices.Contains(got, "/g") {
				t.Errorf("%s: %v", cmd, got)
			}
			continue
		}
		if s := strings.Join(got, " "); s != want {
			t.Errorf("%s:\n got %s\nwant %s", cmd, s, want)
		}
	}
}

func TestSchedule(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var ms []*Meta
	add := func(kind string, age time.Duration) string {
		m := &Meta{ID: fmt.Sprint(len(ms)), Kind: kind, Root: "/r", Time: now.Add(-age).UnixNano()}
		ms = append(ms, m)
		return m.ID
	}
	add("auto", time.Hour)
	recent := add("auto", 20*time.Hour)
	day3a, day3b := add("auto", 72*time.Hour), add("auto", 73*time.Hour)
	start := add("auto", 74*time.Hour)
	asked := add("save", 75*time.Hour)
	weekA, weekB := add("auto", 101*day), add("auto", 101*day+time.Hour)
	ancient := add("save", 400*day)
	drop := surplus(ms, map[string]bool{start: true}, now)
	for id, want := range map[string]bool{recent: false, day3a: false, day3b: true, start: false, asked: false, weekA: false, weekB: true, ancient: true} {
		if drop[id] != want {
			t.Errorf("snapshot %s: dropped=%v", id, drop[id])
		}
	}
}

func TestSizeCap(t *testing.T) {
	t.Setenv("OOPS_HOME", filepath.Join(t.TempDir(), "store"))
	t.Setenv("OOPS_MAX_STORE", "1500B")
	d := t.TempDir()
	for i := 0; i < 3; i++ {
		write(t, d+"/x", strings.Repeat(fmt.Sprint(i), 1000))
		save(t, d)
	}
	// Everything is from today, so the cap must not remove any of it.
	r, err := doClean(-1, true, true)
	must(t, err)
	if r.Dropped != 0 || r.Size != 3000 {
		t.Fatalf("%+v", r)
	}
}

func TestSettingsEdit(t *testing.T) {
	d := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", d)
	t.Setenv("PATH", d) // no claude program
	p := d + "/settings.json"
	for _, orig := range []string{
		"{\n  \"model\": \"x\",\n  \"n\": 12345678901234567890\n}\n", "{}", "{\"a\":1}",
		`{"hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "mine"}]}], "Stop": []}, "z": [1]}`,
	} {
		must(t, os.WriteFile(p, []byte(orig), 0644))
		for i := 0; i < 2; i++ { // twice must equal once
			_, err := setupClaude(false, false)
			must(t, err)
		}
		var c struct {
			Hooks map[string][]any
		}
		must(t, json.Unmarshal([]byte(read(p)), &c))
		if len(c.Hooks["PostToolUse"]) != 1 {
			t.Fatal(read(p))
		}
	}
	must(t, os.WriteFile(p, []byte("{broken"), 0644))
	if _, err := setupClaude(false, false); err == nil || read(p) != "{broken" {
		t.Fatal("must not touch a file it cannot read")
	}
	for _, c := range [][3]string{
		{`{"a":1,"hooks":2,"b":3}`, `{"a":1,"b":3}`, "middle"}, {`{"hooks":2,"b":3}`, `{"b":3}`, "first"}, {`{"b":3,"hooks":2}`, `{"b":3}`, "last"}, {`{"hooks":2}`, `{}`, "only"},
	} {
		out, err := replaceKey([]byte(c[0]), "hooks", nil)
		must(t, err)
		check(t, c[2], string(out), c[1])
	}
}

func TestUIIsLockedDown(t *testing.T) {
	t.Parallel()
	d := realPath(t.TempDir())
	write(t, d+"/p.png", "png")
	write(t, d+"/secret.html", "<script>")
	id := save(t, d).ID
	h := uiHandler("tok", "127.0.0.1:1")
	get := func(host, token, url string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.Host = host
		r.Header.Set("X-Oops-Token", token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, c := range []struct {
		host, token, url string
		code             int
	}{
		{"127.0.0.1:1", "tok", "/api/state", 200}, {"127.0.0.1:1", "", "/api/state", 403}, {"evil.test", "tok", "/api/state", 403},
		{"127.0.0.1:1", "", "/", 200}, {"evil.test", "", "/", 403},
		{"127.0.0.1:1", "", "/api/picture?t=tok&p=p.png&id=" + id, 200}, {"127.0.0.1:1", "", "/api/picture?p=p.png&id=" + id, 403},
		{"127.0.0.1:1", "", "/api/picture?t=tok&p=secret.html&id=" + id, 404},
	} {
		if w := get(c.host, c.token, c.url); w.Code != c.code {
			t.Errorf("%+v: got %d", c, w.Code)
		}
	}
}

func TestDemo(t *testing.T) {
	t.Setenv("OOPS_HOME", os.Getenv("OOPS_HOME"))
	var out bytes.Buffer
	must(t, runDemo(&out, 0))
	if !strings.Contains(out.String(), "Files back: 15000") && !(runtime.GOOS == "windows" && strings.Contains(out.String(), "Files back: 1500.")) {
		t.Fatal(out.String())
	}
}

// Many saves of identical content at once, as parallel agents would do.
func TestSameContentAtOnce(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		d := t.TempDir()
		for k := 0; k < 20; k++ {
			write(t, fmt.Sprintf("%s/%d", d, k), fmt.Sprint("same everywhere ", k))
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := doSave(d, "", nil, big); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

func TestSetupSuggestsProtectingSkills(t *testing.T) {
	d, home := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", d)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows
	if s := nextSteps(); strings.Contains(s, "skills") || !strings.Contains(s, "~/Documents") {
		t.Fatalf("no skills folders: %q", s)
	}
	claude, agents := filepath.Join(d, "skills"), filepath.Join(home, ".agents", "skills")
	for _, p := range []string{claude, agents} {
		must(t, os.MkdirAll(p, 0755))
		if s := nextSteps(); !strings.Contains(s, `oops protect "`+p+`"`) || strings.Count(s, "And your skills") != 1 {
			t.Fatalf("%s not suggested: %q", p, s)
		}
	}
	for _, p := range []string{claude, agents} {
		_, err := doProtect(p, false, big)
		must(t, err)
		defer doProtect(p, true, big)
		if s := nextSteps(); strings.Contains(s, p) {
			t.Fatalf("suggested although already protected: %q", s)
		}
	}
}

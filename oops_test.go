package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// All tests share one store on purpose: it exercises concurrent use.
func TestMain(m *testing.M) {
	d, _ := os.MkdirTemp("", "oops-test")
	os.Setenv("OOPS_HOME", filepath.Join(d, "store"))
	os.Setenv("OOPS_NO_TIDY", "1")
	os.Setenv("OOPS_MIN_FREE", "1B") // the test machine's disk may be nearly full
	os.Setenv("OOPS_VAULT_SOCK", filepath.Join(d, "no-vault"))
	bigFile = 200 << 10 // so that the random tests cover files stored in parts
	c := m.Run()
	os.RemoveAll(d)
	os.Exit(c)
}

var big = Limits{Bytes: 1 << 40, Files: 1 << 40}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t testing.TB, p, s string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(p), 0755))
	must(t, os.WriteFile(p, []byte(s), 0644))
}

// picture describes a tree completely, independently of the scanner.
func picture(t testing.TB, root string) string {
	t.Helper()
	var out []string
	filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		must(t, err)
		s := fmt.Sprintf("%q %v", strings.TrimPrefix(p, root), fi.Mode())
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			must(t, err)
			s += fmt.Sprintf(" %x", b)
		} else if fi.Mode()&os.ModeSymlink != 0 {
			l, _ := os.Readlink(p)
			s += " -> " + l
		}
		out = append(out, s)
		return nil
	})
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func save(t testing.TB, p string) *SaveResult {
	t.Helper()
	r, err := doSave(p, "", nil, big)
	must(t, err)
	return r
}

func undo(t testing.TB, o undoOpts) *UndoResult {
	t.Helper()
	o.lim, o.limit = big, 40
	r, err := doUndo(o)
	must(t, err)
	if !r.OK {
		t.Fatalf("undo failed: %v", r.Failed)
	}
	return r
}

func check(t testing.TB, what, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s differs\n--- got\n%s\n--- want\n%s", what, got, want)
	}
}

func code(err error) string {
	if err == nil {
		return ""
	}
	return asFail(err).Code
}

func TestWholeFolderDeleted(t *testing.T) {
	t.Parallel()
	d := filepath.Join(t.TempDir(), "photos")
	write(t, d+"/2011/a.jpg", "aaa")
	write(t, d+"/2012/b c.jpg", "bbb")
	want := picture(t, d)
	save(t, d)
	must(t, os.RemoveAll(d))
	undo(t, undoOpts{path: d})
	check(t, "tree", picture(t, d), want)
}

func TestUndoRedo(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	write(t, d+"/x", "one")
	before := picture(t, d)
	save(t, d)
	write(t, d+"/x", "two")
	write(t, d+"/new/y", "y")
	after := picture(t, d)
	undo(t, undoOpts{path: d})
	check(t, "undo", picture(t, d), before)
	undo(t, undoOpts{path: d, redo: true})
	check(t, "redo", picture(t, d), after)
	undo(t, undoOpts{path: d, dry: true})
	check(t, "dry run", picture(t, d), after)
	undo(t, undoOpts{path: d, keepNew: true})
	b, _ := os.ReadFile(d + "/new/y")
	x, _ := os.ReadFile(d + "/x")
	check(t, "keep-new", string(b)+string(x), "yone")
}

func TestScopeOnlyTouchesThatPath(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	write(t, d+"/a/deep/f", "1")
	write(t, d+"/b/f", "1")
	save(t, d)
	must(t, os.RemoveAll(d+"/a"))
	write(t, d+"/b/f", "keep me")
	undo(t, undoOpts{path: d + "/a/deep/f"})
	if b, _ := os.ReadFile(d + "/a/deep/f"); string(b) != "1" {
		t.Fatal("not restored")
	}
	if b, _ := os.ReadFile(d + "/b/f"); string(b) != "keep me" {
		t.Fatal("touched something outside the path")
	}
	// Redoing a partial undo by id must not treat the rest as deleted.
	r := undo(t, undoOpts{path: d, redo: true})
	undo(t, undoOpts{id: r.Restored})
	if b, _ := os.ReadFile(d + "/b/f"); string(b) != "keep me" {
		t.Fatal("partial redo removed files outside its scope")
	}
}

func TestFakedTimestampIsNoticed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a documented limit on Windows")
	}
	t.Parallel()
	d := t.TempDir()
	write(t, d+"/x", "aaaa")
	time.Sleep(50 * time.Millisecond)
	save(t, d)
	fi, _ := os.Stat(d + "/x")
	write(t, d+"/x", "bbbb")
	os.Chtimes(d+"/x", fi.ModTime(), fi.ModTime())
	r, err := doDiff(d, "", 40)
	must(t, err)
	if len(r.Modified) != 1 {
		t.Fatalf("missed a same-size, same-date edit: %+v", r)
	}
}

func TestImmediateRewriteIsNoticed(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	for i := 0; i < 100; i++ {
		write(t, d+"/x", fmt.Sprintf("%04d", i))
		save(t, d)
		write(t, d+"/x", "zzzz")
		if r, err := doDiff(d, "", 40); err != nil || r.Total != 1 {
			t.Fatalf("round %d: %+v %v", i, r, err)
		}
	}
}

func TestSymlinkCannotRedirectRestore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs special rights on Windows")
	}
	t.Parallel()
	d, outside := t.TempDir(), t.TempDir()
	write(t, d+"/sub/f", "good")
	write(t, outside+"/f", "precious")
	want := picture(t, d)
	save(t, d)
	must(t, os.RemoveAll(d+"/sub"))
	must(t, os.Symlink(outside, d+"/sub"))
	undo(t, undoOpts{path: d})
	check(t, "tree", picture(t, d), want)
	if b, _ := os.ReadFile(outside + "/f"); string(b) != "precious" {
		t.Fatal("wrote through a symlink")
	}
}

func TestDamagedStoreChangesNothing(t *testing.T) {
	d := t.TempDir()
	write(t, d+"/x", "unique content for damage test")
	save(t, d)
	s, err := openStore(false)
	must(t, err)
	es, _ := s.latestSave(realPath(d), "")
	s.close()
	must(t, os.Truncate(s.objPath(es[0].Hash), 3))
	write(t, d+"/x", "later")
	if _, err := doUndo(undoOpts{path: d, lim: big}); code(err) != "damaged" {
		t.Fatalf("got %v", err)
	}
	if b, _ := os.ReadFile(d + "/x"); string(b) != "later" {
		t.Fatal("changed files despite damage")
	}
}

func TestUnreadableIsReportedAndLeftAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no chmod 0")
	}
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	t.Parallel()
	d := t.TempDir()
	write(t, d+"/locked/f", "1")
	must(t, os.Chmod(d+"/locked", 0))
	defer os.Chmod(d+"/locked", 0755)
	if r := save(t, d); r.BlockedN != 1 {
		t.Fatalf("not reported: %+v", r)
	}
	must(t, os.Chmod(d+"/locked", 0755))
	r, err := doUndo(undoOpts{path: d, lim: big})
	must(t, err)
	if r.OK {
		t.Fatal("should say it could not judge the folder")
	}
	if _, err := os.Stat(d + "/locked/f"); err != nil {
		t.Fatal("deleted a file it had no backup of")
	}
}

func TestReadOnlyFolders(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	write(t, d+"/ro/f", "1")
	must(t, os.Chmod(d+"/ro", 0555))
	defer os.Chmod(d+"/ro", 0755)
	want := picture(t, d)
	save(t, d)
	must(t, os.Chmod(d+"/ro", 0755))
	must(t, os.Remove(d+"/ro/f"))
	must(t, os.Chmod(d+"/ro", 0555))
	undo(t, undoOpts{path: d})
	check(t, "tree", picture(t, d), want)
}

func TestLimitsExcludeAndErrors(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	write(t, d+"/skip/f", "1")
	write(t, d+"/x", "12345")
	if _, err := doSave(d, "", nil, Limits{Bytes: 3}); code(err) != "too_big" {
		t.Fatal(err)
	}
	if _, err := doSave(d, "", nil, Limits{Files: 1}); code(err) != "too_big" {
		t.Fatal(err)
	}
	if _, err := doDiff(d, "", 1); code(err) != "not_found" {
		t.Fatal(err)
	}
	_, err := doSave(d, "", []string{"skip"}, big)
	must(t, err)
	if _, err := doUndo(undoOpts{path: d + "/typo", lim: big}); code(err) != "not_found" {
		t.Fatal("a mistyped path must not look like success")
	}
	if _, err := doDiff(d+"/typo", "", 40); code(err) != "not_found" {
		t.Fatal("a mistyped path must not look unchanged")
	}
	write(t, d+"/skip/f", "mine")
	os.Remove(d + "/x")
	undo(t, undoOpts{path: d})
	if b, _ := os.ReadFile(d + "/skip/f"); string(b) != "mine" {
		t.Fatal("touched an excluded folder")
	}
}

func TestMovesAndRepeatSave(t *testing.T) {
	t.Parallel()
	d := t.TempDir()
	for i := 0; i < 100; i++ {
		write(t, fmt.Sprintf("%s/in/%d", d, i), fmt.Sprint("file ", i))
	}
	a := save(t, d)
	if b := save(t, d); !b.Unchanged || b.ID != a.ID || b.Copied != 0 {
		t.Fatalf("%+v", b)
	}
	must(t, os.Rename(d+"/in", d+"/out"))
	r, err := doDiff(d, "", 40)
	must(t, err)
	if r.Counts["moved"] != 100 || r.Total != 100 || len(r.Moved) != 10 || r.More != 90 {
		t.Fatalf("%+v", r)
	}
}

// Random edits of every kind, then undo and redo must both be exact.
func TestRandomChaos(t *testing.T) {
	for seed := int64(0); seed < 150; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewSource(seed))
			d := t.TempDir()
			names := []string{"a", "b", "a-b", "a.b", "é ü", "new\nline", "bad\xff"}
			spot := func() string {
				p := d
				for i := 0; i <= r.Intn(4); i++ {
					p += "/" + names[r.Intn(len(names))]
				}
				return p
			}
			mess := func(n int) {
				for i := 0; i < n; i++ {
					p := spot()
					switch r.Intn(9) {
					case 0:
						os.RemoveAll(p)
					case 1:
						os.MkdirAll(p, 0755)
					case 2:
						os.MkdirAll(filepath.Dir(p), 0755)
						os.Symlink("a", p)
					case 3:
						os.Rename(p, spot())
					case 4:
						if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink == 0 {
							os.Chmod(p, os.FileMode(0700|r.Intn(64)))
						}
					default:
						os.MkdirAll(filepath.Dir(p), 0755)
						b := make([]byte, []int{0, 1, 300, 300 << 10}[r.Intn(4)])
						r.Read(b)
						os.WriteFile(p, b, 0644)
					}
				}
			}
			mess(40)
			before := picture(t, d)
			save(t, d)
			mess(25)
			after := picture(t, d)
			undo(t, undoOpts{path: d})
			check(t, "undo", picture(t, d), before)
			undo(t, undoOpts{path: d, redo: true})
			check(t, "redo", picture(t, d), after)
		})
	}
}

// Not parallel: clean affects the whole shared store.
func TestCleanKeepsWhatIsNeeded(t *testing.T) {
	t.Setenv("OOPS_HOME", filepath.Join(t.TempDir(), "store"))
	d := t.TempDir()
	write(t, d+"/stays", "stays")
	write(t, d+"/x", "old old old")
	save(t, d)
	write(t, d+"/x", "new")
	save(t, d)
	if r, err := doClean(1, false, true); err != nil || r.Dropped != 1 || r.Freed != 11 {
		t.Fatalf("%+v %v", r, err)
	}
	if l, _ := doList("", 0); l.Total != 2 {
		t.Fatal("dry run deleted something")
	}
	_, err := doClean(1, true, true)
	must(t, err)
	want := picture(t, d)
	os.Remove(d + "/x")
	os.Remove(d + "/stays")
	undo(t, undoOpts{path: d})
	check(t, "tree", picture(t, d), want)
}

func TestMCPAndCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	t.Parallel()
	d := t.TempDir()
	write(t, d+"/x", "1")
	call := func(name string, a map[string]any) map[string]any {
		js, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{"name": name, "arguments": a}})
		var out bytes.Buffer
		serveMCP(bytes.NewReader(append(js, '\n')), &out)
		var r struct {
			Result struct{ Content []struct{ Text string } }
		}
		must(t, json.Unmarshal(out.Bytes(), &r))
		var v map[string]any
		must(t, json.Unmarshal([]byte(r.Result.Content[0].Text), &v))
		return v
	}
	if v := call("save", map[string]any{"path": d}); v["ok"] != true {
		t.Fatal(v)
	}
	if v := call("save", map[string]any{"path": "relative"}); v["error"] != "usage" {
		t.Fatal(v)
	}
	os.Remove(d + "/x")
	if v := call("undo", map[string]any{"path": d}); v["ok"] != true {
		t.Fatal(v)
	}
	if handleRPC([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)) != nil {
		t.Fatal("answered a notification")
	}
	var so, se bytes.Buffer
	if c := cli([]string{"run", d, "--", "sh", "-c", "echo hi; rm " + d + "/x; exit 9"}, strings.NewReader(""), &so, &se); c != 9 || so.String() != "hi\n" || !strings.Contains(se.String(), `"deleted":["x"]`) {
		t.Fatal(c, so.String(), se.String())
	}
	for _, bad := range [][]string{{"undo", "--dryrun"}, {"nope"}, {"save", "a", "b"}, {"diff", "--limit", "x"}, {"save", "--max-size", "lots"}} {
		if c := cli(bad, nil, &so, &se); c != 2 {
			t.Fatal(bad, c)
		}
	}
}

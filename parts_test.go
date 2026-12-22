package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func noise(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func ownStore(t *testing.T) string {
	d := filepath.Join(t.TempDir(), "store")
	t.Setenv("OOPS_HOME", d)
	return d
}

func diskUse(t *testing.T, dirs ...string) (n int64) {
	for _, d := range dirs {
		filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				fi, err := e.Info()
				must(t, err)
				n += fi.Size()
			}
			return nil
		})
	}
	return
}

func put(t *testing.T, p string, b []byte) { t.Helper(); must(t, os.WriteFile(p, b, 0644)) }

func same2(t *testing.T, p string, want []byte) {
	t.Helper()
	b, err := os.ReadFile(p)
	must(t, err)
	if !bytes.Equal(b, want) {
		t.Fatalf("%s: %d bytes came back different", p, len(b))
	}
}

func TestSmallEditsToBigFilesAreCheap(t *testing.T) {
	st := ownStore(t)
	d := t.TempDir()
	p := d + "/db"
	v := [][]byte{noise(1, 20<<20)}
	mid := bytes.Clone(v[0])
	copy(mid[10<<20:], "changed in place")
	v = append(v, mid, append([]byte("inserted at the start"), mid...), append(bytes.Clone(mid), "appended"...), mid[5000:])
	var ids []string
	for i, b := range v {
		put(t, p, b)
		r := save(t, d)
		ids = append(ids, r.ID)
		if i == 0 && r.Copied != int64(len(b)) || i > 0 && r.Copied > 1100<<10 {
			t.Fatalf("version %d copied %d bytes", i, r.Copied)
		}
	}
	if n := diskUse(t, st+"/objects"); n != 0 {
		t.Fatal("stored whole as well: ", n)
	}
	for i, id := range ids {
		undo(t, undoOpts{path: d, id: id})
		same2(t, p, v[i])
	}
}

func TestOddBigFiles(t *testing.T) {
	ownStore(t)
	d := t.TempDir()
	want := map[string][]byte{}
	for i, n := range []int{256 << 10, 256<<10 + 1, 512 << 10, 512<<10 + 1, 1 << 20, 1<<20 + 1, 3<<20 - 1} {
		want[fmt.Sprintf("noise%d", i)] = noise(int64(i), n)
		want[fmt.Sprintf("zeros%d", i)] = make([]byte, n)
	}
	for n, b := range want {
		put(t, filepath.Join(d, n), b)
	}
	save(t, d)
	for n := range want {
		os.Remove(filepath.Join(d, n))
	}
	undo(t, undoOpts{path: d})
	for n, b := range want {
		same2(t, filepath.Join(d, n), b)
	}
}

// If this fails, everyone's big files get stored in full again after updating.
func TestCutsNeverMove(t *testing.T) {
	b := noise(7, 8<<20)
	h := sha256.New()
	for _, c := range []cutter{cutterFor(1), cutterFor(1 << 30)} {
		for at := 0; at < len(b); {
			z := c.next(b[at:])
			if z > c.max || z <= c.min && at+z < len(b) {
				t.Fatal("part size out of range: ", z)
			}
			at += z
			fmt.Fprintln(h, at)
		}
	}
	if got := fmt.Sprintf("%x", h.Sum(nil))[:16]; got != "3c438faa82a1928d" {
		t.Fatal(got)
	}
}

func TestDamagedPartsChangeNothing(t *testing.T) {
	st := ownStore(t)
	d := t.TempDir()
	p := d + "/f"
	b := noise(3, 2<<20)
	for _, what := range []string{"part missing", "part short", "list short", "list missing"} {
		put(t, p, b)
		save(t, d)
		parts, _ := filepath.Glob(st + "/parts/*/*")
		lists, _ := filepath.Glob(st + "/big/*/*")
		if len(parts) < 4 || len(lists) != 1 {
			t.Fatal(len(parts), len(lists))
		}
		switch what {
		case "part missing":
			must(t, os.Remove(parts[1]))
		case "part short":
			must(t, os.Truncate(parts[1], 3))
		case "list short":
			must(t, os.Truncate(lists[0], 50))
		case "list missing":
			must(t, os.Remove(lists[0]))
		}
		put(t, p, []byte("later"))
		if _, err := doUndo(undoOpts{path: d, lim: big}); code(err) != "damaged" {
			t.Fatalf("%s: got %v", what, err)
		}
		if read(p) != "later" {
			t.Fatal(what + ": changed files despite damage")
		}
		_, err := doClean(-1, false, true)
		must(t, err)
		put(t, p, b) // seeing the content again repairs the store
		r, err := doSave(d, "again", nil, big)
		must(t, err)
		os.Remove(p)
		undo(t, undoOpts{path: d, id: r.ID})
		same2(t, p, b)
	}
	// Same size, wrong content: only the final checksum can tell.
	parts, _ := filepath.Glob(st + "/parts/*/*")
	x, _ := os.ReadFile(parts[0])
	x[0]++
	put(t, parts[0], x)
	os.Remove(p)
	if r, err := doUndo(undoOpts{path: d, lim: big}); err != nil || r.OK || read(p) != "<missing>" {
		t.Fatalf("restored a damaged file: %+v %v", r, err)
	}
}

func TestCleanKeepsSharedParts(t *testing.T) {
	st := ownStore(t)
	d := t.TempDir()
	b := noise(4, 6<<20)
	put(t, d+"/f", b)
	save(t, d)
	b = bytes.Clone(b)
	copy(b[3<<20:], "edit")
	put(t, d+"/f", b)
	save(t, d)
	before := diskUse(t, st+"/parts")
	dry, err := doClean(1, false, true)
	must(t, err)
	r, err := doClean(1, true, true)
	must(t, err)
	after := diskUse(t, st+"/parts")
	if after != int64(len(b)) || before-after <= 0 || r.Freed < before-after || dry.Freed != r.Freed {
		t.Fatalf("before %d after %d %+v", before, after, r)
	}
	if ls, _ := filepath.Glob(st + "/big/*/*"); len(ls) != 1 {
		t.Fatal(ls)
	}
	if r, err = doClean(-1, true, true); err != nil || r.Size != after || r.Freed != 0 {
		t.Fatalf("size on disk %d: %+v %v", after, r, err)
	}
	os.Remove(d + "/f")
	undo(t, undoOpts{path: d})
	same2(t, d+"/f", b)
}

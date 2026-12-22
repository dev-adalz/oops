package oops

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestVaultCoversEarlierSaves(t *testing.T) {
	tmp := t.TempDir()
	store, sock := filepath.Join(tmp, "store"), filepath.Join(tmp, "s")
	t.Setenv("OOPS_HOME", store)
	t.Setenv("OOPS_VAULT_SOCK", sock)
	d, e := realPath(t.TempDir()), realPath(t.TempDir())
	write(t, d+"/x", "before the vault")
	write(t, e+"/y", "also before")
	save(t, d)
	save(t, e)
	go vaultServe(os.Getuid(), store, filepath.Join(tmp, "vault"), sock)
	for i := 0; i < 200 && !vaultPresent(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	wipe := func() {
		must(t, os.RemoveAll(store))
		os.Remove(d + "/x")
		os.Remove(e + "/y")
		_, err := doRecover()
		must(t, err)
	}
	if !save(t, d).Unchanged { // reusing an old snapshot must still hand it over
		t.Fatal("expected a reused snapshot")
	}
	n, err := vaultSync()
	must(t, err)
	if n != 2 {
		t.Fatal(n)
	}
	wipe()
	undo(t, undoOpts{path: d})
	undo(t, undoOpts{path: e})
	if read(d+"/x") != "before the vault" || read(e+"/y") != "also before" {
		t.Fatal("not recovered")
	}
}

func startVault(t *testing.T) (store, vault string) {
	tmp := t.TempDir()
	store, vault = filepath.Join(tmp, "store"), filepath.Join(tmp, "vault")
	sock := filepath.Join(tmp, "s")
	t.Setenv("OOPS_HOME", store)
	t.Setenv("OOPS_VAULT_SOCK", sock)
	go vaultServe(os.Getuid(), store, vault, sock)
	for i := 0; i < 200 && !vaultPresent(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	return
}

func TestVaultKeepsParts(t *testing.T) {
	store, dst := startVault(t)
	d := t.TempDir()
	v := [][]byte{noise(5, 4<<20), noise(5, 4<<20)}
	copy(v[1][1<<20:], "edit")
	var ids []string
	for _, b := range v {
		put(t, d+"/f", b)
		ids = append(ids, save(t, d).ID)
	}
	if n := diskUse(t, dst+"/parts"); n <= 4<<20 || n > 6<<20 || diskUse(t, dst+"/objects") != 0 {
		t.Fatal("vault holds ", n)
	}
	// Expiring must keep every part a list still needs, and drop strays.
	stray := dst + "/parts/00/" + "stray"
	write(t, stray, "x")
	w := &vault{uid: os.Getuid(), src: store, dst: dst}
	must(t, w.expire(time.Now()))
	if read(stray) != "<missing>" {
		t.Fatal("stray part kept")
	}
	must(t, os.RemoveAll(store))
	_, err := doRecover()
	must(t, err)
	for i, id := range ids {
		undo(t, undoOpts{path: d, id: id})
		same2(t, d+"/f", v[i])
	}
}

// A vault service from before 0.4 answers "bad request" and knows only objects/.
func TestOldVaultGetsWholeFiles(t *testing.T) {
	tmp := t.TempDir()
	store := filepath.Join(tmp, "store")
	t.Setenv("OOPS_HOME", store)
	t.Setenv("OOPS_VAULT_SOCK", filepath.Join(tmp, "s"))
	l, err := net.Listen("unix", filepath.Join(tmp, "s"))
	must(t, err)
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for sc := bufio.NewScanner(c); sc.Scan(); {
					if strings.HasPrefix(sc.Text(), "seal ") {
						io.WriteString(c, "ok 0\n")
					} else {
						io.WriteString(c, "err bad request\n")
					}
				}
			}()
		}
	}()
	d := t.TempDir()
	b := noise(6, 1<<20)
	put(t, d+"/f", b)
	save(t, d)
	if diskUse(t, store+"/objects") != 1<<20 || diskUse(t, store+"/parts", store+"/big") != 0 {
		t.Fatal("not stored whole")
	}
	os.Remove(d + "/f")
	undo(t, undoOpts{path: d})
	same2(t, d+"/f", b)
}

func TestVaultAcceptsWhatItSealed(t *testing.T) {
	v := &vault{uid: 1000, gid: 1000}
	const reg, link = syscall.S_IFREG, syscall.S_IFLNK
	for _, c := range []struct {
		uid, gid, mode uint32
		want           bool
	}{
		{1000, 1000, reg | 0600, true},
		{0, 1000, reg | 0440, true}, // sealed earlier
		{0, 0, reg | 0440, false},
		{0, 1000, reg | 0640, false},
		{0, 1000, reg | 04440, false},
		{1001, 1000, reg | 0440, false},
		{0, 1000, link | 0440, false},
		{1000, 1000, link | 0777, false},
	} {
		if got := v.accepts(&syscall.Stat_t{Uid: c.uid, Gid: c.gid, Mode: c.mode}); got != c.want {
			t.Errorf("uid %d gid %d mode %o: %v", c.uid, c.gid, c.mode, got)
		}
	}
}

// One snapshot that cannot be added must not keep the rest out.
func TestVaultSyncKeepsGoing(t *testing.T) {
	store, dst := startVault(t)
	sock := os.Getenv("OOPS_VAULT_SOCK")
	t.Setenv("OOPS_VAULT_SOCK", sock+"-off")
	var ds []string
	for _, x := range []string{"one", "two", "three"} {
		d := t.TempDir()
		write(t, d+"/f", x)
		save(t, d)
		ds = append(ds, d)
	}
	s, err := openStore(false)
	must(t, err)
	es, _ := s.latestSave(realPath(ds[1]), "")
	s.close()
	must(t, os.Remove(s.objPath(es[0].Hash)))
	t.Setenv("OOPS_VAULT_SOCK", sock)
	n, err := vaultSync()
	if n != 2 || err == nil || !strings.Contains(err.Error(), "1 of 3") {
		t.Fatal(n, err)
	}
	if ps, _ := filepath.Glob(dst + "/snaps/*/*"); len(ps) != 2 {
		t.Fatal(store, ps)
	}
}

func TestWaitForVault(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s")
	if waitForVault(sock, 60*time.Millisecond) == nil {
		t.Fatal("nothing is listening")
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		if l, err := net.Listen("unix", sock); err == nil {
			defer l.Close()
			l.Accept()
		}
	}()
	must(t, waitForVault(sock, 10*time.Second))
}

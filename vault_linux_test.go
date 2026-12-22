package main

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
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

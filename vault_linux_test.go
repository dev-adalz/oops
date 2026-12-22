package main

import (
	"os"
	"path/filepath"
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

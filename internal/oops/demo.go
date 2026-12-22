package oops

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// runDemo plays out a disaster and the rescue in a throwaway folder, using a
// throwaway store, so it cannot touch anything real.
func runDemo(out io.Writer, pause time.Duration) error {
	tmp, err := os.MkdirTemp("", "oops-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	old, had := os.LookupEnv("OOPS_HOME")
	oldV, hadV := os.LookupEnv("OOPS_VAULT_SOCK")
	os.Setenv("OOPS_HOME", filepath.Join(tmp, "store"))
	os.Setenv("OOPS_VAULT_SOCK", filepath.Join(tmp, "none"))
	defer func() {
		os.Unsetenv("OOPS_HOME")
		os.Unsetenv("OOPS_VAULT_SOCK")
		if had {
			os.Setenv("OOPS_HOME", old)
		}
		if hadV {
			os.Setenv("OOPS_VAULT_SOCK", oldV)
		}
	}()
	perYear := 1000
	if runtime.GOOS == "windows" { // creating files is far slower there
		perYear = 100
	}
	d := filepath.Join(tmp, "Desktop")
	for y := 2011; y < 2026; y++ {
		p := filepath.Join(d, "Family Photos", fmt.Sprint(y))
		if err := os.MkdirAll(p, 0755); err != nil {
			return err
		}
		for i := 0; i < perYear; i++ {
			if err := os.WriteFile(filepath.Join(p, fmt.Sprintf("IMG_%04d.jpg", i)), []byte(fmt.Sprintf("photo %d %d", y, i)), 0644); err != nil {
				return err
			}
		}
	}
	say := func(f string, a ...any) { fmt.Fprintf(out, f+"\n", a...); time.Sleep(pause) }
	count := func() (n int) {
		filepath.WalkDir(d, func(p string, e os.DirEntry, err error) error {
			if err == nil && !e.IsDir() {
				n++
			}
			return nil
		})
		return
	}
	lim := Limits{Bytes: defaultMaxBytes, Files: defaultMaxFiles}
	say("A desktop with 15 years of family photos: %d files.\n", count())
	say("$ oops save Desktop")
	r, err := doSave(d, "", nil, lim)
	if err != nil {
		return err
	}
	say("Saved in %d ms.\n", r.Ms)
	say("agent> I'll tidy up your desktop!")
	say("agent> $ rm -rf \"Desktop/Family Photos\"")
	if err := os.RemoveAll(filepath.Join(d, "Family Photos")); err != nil {
		return err
	}
	say("Files left: %d\n", count())
	say("$ oops undo Desktop")
	u, err := doUndo(undoOpts{path: d, lim: lim, limit: 4})
	if err != nil {
		return err
	}
	say("Reverted %d changes in %d ms.\n", u.Total, u.Ms)
	say("Files back: %d. Nothing outside this throwaway demo folder was touched.", count())
	return nil
}

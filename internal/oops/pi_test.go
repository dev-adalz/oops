package oops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func there(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func TestPiSetup(t *testing.T) {
	d := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", d)
	p := filepath.Join(d, "extensions", "oops.ts")
	if _, err := setupPi(true, false); err != nil || there(p) {
		t.Fatal("a dry run must not write", err)
	}
	for i := 0; i < 2; i++ {
		_, err := setupPi(false, false)
		must(t, err)
	}
	if s := read(p); !strings.HasPrefix(s, piMark) || strings.Contains(s, `const OOPS = "oops";`) {
		t.Fatal("the extension must name this program", s[:300])
	}
	_, err := setupPi(false, true)
	must(t, err)
	if there(p) {
		t.Fatal("still there")
	}
	write(t, p, "// somebody else's")
	for _, remove := range []bool{false, true} {
		if _, err := setupPi(false, remove); err == nil || read(p) != "// somebody else's" {
			t.Fatal("must not touch a file it did not make")
		}
	}
}

// Runs the extension for real in Node, against a real oops. See testdata/pi.mjs.
func TestPiExtension(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("needs Node")
	}
	if exec.Command(node, "--experimental-strip-types", "-e", "0").Run() != nil {
		t.Skip("needs Node 22.6 or newer, as pi does")
	}
	d := realPath(t.TempDir())
	exe := filepath.Join(d, "oops")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", exe, "../..").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	home := filepath.Join(d, "home")
	must(t, os.MkdirAll(home, 0755))
	env := append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "OOPS_HOME="+filepath.Join(d, "store"),
		"PI_CODING_AGENT_DIR="+filepath.Join(d, "pi"))
	c := exec.Command(exe, "setup", "pi")
	c.Env = env
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	files := filepath.Join(d, "files")
	must(t, os.MkdirAll(files, 0755))
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute) // it must also quit by itself
	defer cancel()
	c = exec.CommandContext(ctx, node, "--experimental-strip-types", "--no-warnings", "testdata/pi.mjs", filepath.Join(d, "pi", "extensions", "oops.ts"), exe, files)
	c.Env = env
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("%s", out)
}

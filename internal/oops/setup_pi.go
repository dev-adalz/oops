package oops

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

//go:embed pi.ts
var piSource string

// piMark is the first line of the extension. Without it, the file is not ours.
const piMark = "// oops for pi:"

func piExtension() string {
	d := os.Getenv("PI_CODING_AGENT_DIR")
	home, _ := os.UserHomeDir()
	if d == "" {
		d = filepath.Join(home, ".pi", "agent")
	} else if d == "~" || strings.HasPrefix(d, "~/") {
		d = filepath.Join(home, d[1:])
	}
	return filepath.Join(d, "extensions", "oops.ts")
}

func setupPi(dry, remove bool) (string, error) {
	p := realPath(piExtension())
	old, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	exists := err == nil
	if exists && !strings.HasPrefix(string(old), piMark) {
		return "", fail("error", p+" was not made by oops", "move it away first; nothing was changed")
	}
	if remove {
		if !exists {
			return "There is no oops extension in " + p + "\n", nil
		}
		if dry {
			return "Would delete " + p + "\n", nil
		}
		if err := os.Remove(p); err != nil {
			return "", err
		}
		return "Deleted " + p + "\nRestart pi, or type /reload in it.\n", nil
	}
	exe, _ := json.Marshal(exePath())
	src := strings.Replace(piSource, `const OOPS = "oops";`, "const OOPS = "+string(exe)+";", 1)
	if dry {
		return fmt.Sprintf("Would write %s:\n\n%s", p, src), nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return "", err
	}
	tmp := p + ".tmp" + randHex(4)
	if err := os.WriteFile(tmp, []byte(src), 0644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return "Added " + p + "\nNew pi sessions are covered. In one that is open, type /reload.\n" + nextSteps(), nil
}

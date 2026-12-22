// oops: instant undo for anything an AI agent does to your files.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const version = "0.1.0"

const help = `oops - instant undo for anything an AI agent does to your files

  oops save [folder] [-m note]     remember how a folder looks right now
  oops diff [path] [--id ID]       what changed since the last save
  oops undo [path] [--id ID]       put it back (undo itself can be undone)
  oops redo [path]                 reverse the last undo
  oops run [folder] -- command     save, run the command, report what it changed
  oops list [path]                 saved snapshots, newest first
  oops clean [--keep N] [--yes]    drop old snapshots and free space

  oops guide                       short instructions to give an AI agent
  oops setup                       connect Claude Code and other agents
  oops mcp                         run as an MCP server (agents start this)

Options
  --json / --text      output format (JSON is automatic when not a terminal)
  --dry-run            undo/redo: show what would happen
  --keep-new           undo: do not remove files created since the save
  --exclude NAME       save/run: leave out a name or glob (repeatable)
  --limit N            max paths to print (default 40, 0 = all)
  --max-size SIZE      refuse to copy more than this (default 20GB)
  --max-files N        refuse folders with more items (default 5000000)

Exit codes: 0 ok, 1 error, 2 bad usage, 3 not found, 4 too big, 5 partly done
`

const guide = `oops gives you undo for any folder, including what shell commands do.

1. Before changing, moving or deleting a user's files:  oops save <folder>
   It is cheap to repeat: unchanged files are not read or copied again.
2. After the work:  oops diff <folder>
   Check that only what you intended changed.
3. If something is wrong:  oops undo <folder or single file>
   Undo reverts EVERY change under that path since the save, including the
   user's own edits, so pass the narrowest path and use --dry-run if unsure.
   To bring back deleted files but keep new ones, add --keep-new.
   oops redo reverses an undo.

Output is one JSON object. "ok": false comes with "error", "message", "hint";
follow the hint. If "not_protected" is present, those paths have no backup.
Never run "oops clean" unless the user asks: it deletes history.
`

type args struct {
	pos     []string
	cmd     []string
	flags   map[string]string
	exclude []string
}

var boolFlags = map[string]bool{"json": true, "text": true, "dry-run": true, "keep-new": true, "yes": true}

var allowed = map[string]string{
	"save": "m exclude max-size max-files", "run": "m exclude max-size max-files limit",
	"diff": "id limit", "undo": "id limit dry-run keep-new max-size max-files",
	"redo": "id limit dry-run max-size max-files", "list": "limit", "clean": "keep yes",
}

func usage(msg string) error { return fail("usage", msg, "run `oops help`") }

func parse(name string, in []string) (*args, error) {
	a := &args{flags: map[string]string{}}
	for i := 0; i < len(in); i++ {
		s := in[i]
		if s == "--" {
			if name == "run" {
				a.cmd = in[i+1:]
			} else {
				a.pos = append(a.pos, in[i+1:]...)
			}
			break
		}
		if len(s) < 2 || s[0] != '-' {
			a.pos = append(a.pos, s)
			continue
		}
		k, v, eq := strings.Cut(strings.TrimLeft(s, "-"), "=")
		if k != "json" && k != "text" && !strings.Contains(" "+allowed[name]+" ", " "+k+" ") {
			return nil, usage("unknown option " + s + " for " + name)
		}
		if boolFlags[k] {
			if eq {
				return nil, usage("--" + k + " takes no value")
			}
			v = "1"
		} else if !eq {
			if i++; i >= len(in) {
				return nil, usage(s + " needs a value")
			}
			v = in[i]
		}
		if k == "exclude" {
			a.exclude = append(a.exclude, v)
		} else {
			a.flags[k] = v
		}
	}
	if len(a.pos) > 1 {
		return nil, usage("expected one path, got " + strconv.Itoa(len(a.pos)))
	}
	return a, nil
}

func (a *args) path() string {
	if len(a.pos) > 0 {
		return a.pos[0]
	}
	return ""
}

func (a *args) num(k string, def int) (int, error) {
	v, ok := a.flags[k]
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, usage("--" + k + " needs a whole number")
	}
	return n, nil
}

func (a *args) limits() (Limits, error) {
	l := Limits{Bytes: defaultMaxBytes}
	n, err := a.num("max-files", defaultMaxFiles)
	if err != nil {
		return l, err
	}
	l.Files = int64(n)
	if v, ok := a.flags["max-size"]; ok {
		up := strings.TrimSuffix(strings.ToUpper(v), "B")
		mul := 1.0
		if i := strings.IndexAny(up, "KMGT"); i >= 0 && i == len(up)-1 {
			mul = map[byte]float64{'K': 1e3, 'M': 1e6, 'G': 1e9, 'T': 1e12}[up[i]]
			up = up[:i]
		}
		f, err := strconv.ParseFloat(up, 64)
		if err != nil || !(f > 0 && f*mul < 9e18) {
			return l, usage("--max-size needs a size like 500MB or 100GB")
		}
		l.Bytes = int64(f * mul)
	}
	return l, nil
}

func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 && f.Name() != os.DevNull
}

func main() { os.Exit(cli(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func cli(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	text := false
	if f, ok := stdout.(*os.File); ok {
		text = isTTY(f)
	}
	if len(argv) == 0 {
		fmt.Fprint(stdout, help)
		return 0
	}
	name := argv[0]
	switch name {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, help)
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, version)
		return 0
	case "guide":
		fmt.Fprint(stdout, guide)
		return 0
	case "setup":
		fmt.Fprint(stdout, setupText())
		return 0
	case "mcp":
		serveMCP(stdin, stdout)
		return 0
	case "hook":
		runHook(stdin, stdout)
		return 0
	}
	if _, ok := allowed[name]; !ok {
		return report(nil, usage("unknown command "+name), text, stdout, stderr)
	}
	a, err := parse(name, argv[1:])
	if err != nil {
		return report(nil, err, text, stdout, stderr)
	}
	if a.flags["json"] != "" {
		text = false
	} else if a.flags["text"] != "" {
		text = true
	}
	if name == "run" {
		return runWrapped(a, text, stdin, stdout, stderr)
	}
	v, err := dispatch(name, a)
	return report(v, err, text, stdout, stderr)
}

func dispatch(name string, a *args) (any, error) {
	limit, err := a.num("limit", 40)
	if err != nil {
		return nil, err
	}
	lim, err := a.limits()
	if err != nil {
		return nil, err
	}
	switch name {
	case "save":
		return doSave(orDot(a.path()), a.flags["m"], a.exclude, lim)
	case "diff":
		return doDiff(a.path(), a.flags["id"], limit)
	case "undo", "redo":
		return doUndo(undoOpts{path: a.path(), id: a.flags["id"], redo: name == "redo",
			dry: a.flags["dry-run"] != "", keepNew: a.flags["keep-new"] != "", limit: limit, lim: lim})
	case "list":
		return doList(a.path(), limit)
	case "clean":
		keep, err := a.num("keep", 20)
		if err != nil {
			return nil, err
		}
		return doClean(keep, a.flags["yes"] != "")
	}
	return nil, usage("unknown command " + name)
}

func orDot(p string) string {
	if p == "" {
		return "."
	}
	return p
}

func report(v any, err error, text bool, stdout, stderr io.Writer) int {
	if err != nil {
		f := asFail(err)
		if text {
			fmt.Fprintf(stderr, "oops: %s\n", f.Msg)
			if f.Hint != "" {
				fmt.Fprintf(stderr, "      %s\n", f.Hint)
			}
		} else {
			writeJSON(stdout, errJSON(f))
		}
		switch f.Code {
		case "usage":
			return 2
		case "not_found":
			return 3
		case "too_big", "disk_full":
			return 4
		}
		return 1
	}
	if text {
		fmt.Fprint(stdout, prose(v))
	} else {
		writeJSON(stdout, v)
	}
	if u, ok := v.(*UndoResult); ok && !u.OK {
		return 5
	}
	return 0
}

func asFail(err error) *Fail {
	var f *Fail
	if errors.As(err, &f) {
		return f
	}
	return &Fail{"error", err.Error(), ""}
}

type errOut struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
	Msg   string `json:"message"`
	Hint  string `json:"hint,omitempty"`
}

func errJSON(f *Fail) errOut { return errOut{false, f.Code, f.Msg, f.Hint} }

func writeJSON(w io.Writer, v any) {
	e := json.NewEncoder(w)
	e.SetEscapeHTML(false)
	e.Encode(v)
}

// runWrapped keeps the command's own output and exit code intact; the report
// goes to stderr.
func runWrapped(a *args, text bool, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(a.cmd) == 0 {
		return report(nil, usage("nothing to run; put the command after --"), text, stderr, stderr)
	}
	limit, err := a.num("limit", 40)
	if err != nil {
		return report(nil, err, text, stderr, stderr)
	}
	lim, err := a.limits()
	if err != nil {
		return report(nil, err, text, stderr, stderr)
	}
	sv, err := doSave(orDot(a.path()), a.flags["m"], a.exclude, lim)
	if err != nil { // no safety net, so do not run it
		return report(nil, err, text, stderr, stderr)
	}
	c := exec.Command(a.cmd[0], a.cmd[1:]...)
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM) // let the child decide; still report
	defer signal.Stop(sig)
	code := 0
	if err := c.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if code = ee.ExitCode(); code < 0 {
				code = 128 + int(ee.Sys().(syscall.WaitStatus).Signal())
			}
		} else {
			report(nil, fail("cannot_run", err.Error(), "check the command name"), text, stderr, stderr)
			return 127
		}
	}
	d, err := doDiff(sv.Root, sv.ID, limit)
	report(d, err, text, stderr, stderr)
	return code
}

func prose(v any) string {
	var b strings.Builder
	p := func(f string, x ...any) { fmt.Fprintf(&b, f, x...) }
	changes := func(c Changes) {
		for _, x := range c.Deleted {
			p("  - %q\n", x)
		}
		for _, x := range c.Modified {
			p("  ~ %q\n", x)
		}
		for _, x := range c.Added {
			p("  + %q\n", x)
		}
		for _, x := range c.Moved {
			p("  > %q -> %q\n", x[0], x[1])
		}
		if c.More > 0 {
			p("  ... and %d more (--limit 0 shows all)\n", c.More)
		}
	}
	switch r := v.(type) {
	case *SaveResult:
		if r.Unchanged {
			p("Already saved, nothing changed since %s.\n", r.ID)
		} else {
			p("Saved %s as %s: %d files, %s (%s newly copied) in %d ms.\n", r.Root, r.ID, r.Files, human(r.Bytes), human(r.Copied), r.Ms)
		}
		if r.BlockedN > 0 {
			p("Warning: %d items could not be read and are NOT protected:\n", r.BlockedN)
			for _, x := range r.Blocked {
				p("  ! %q\n", x)
			}
		}
	case *DiffResult:
		if r.Total == 0 {
			p("No changes since %s.\n", r.Since)
		} else {
			p("%d changes since %s (- deleted, ~ modified, + added, > moved):\n", r.Total, r.Since)
			changes(r.Changes)
		}
		for _, x := range r.Unknown {
			p("  ? %q could not be checked\n", x)
		}
	case *UndoResult:
		switch {
		case r.Total == 0:
			p("Nothing to do, it already matches %s.\n", r.Restored)
		case r.DryRun:
			p("Would revert %d changes to get back to %s:\n", r.Total, r.Restored)
		case r.OK:
			p("Reverted %d changes, back to %s in %d ms. `oops redo` reverses this.\n", r.Total, r.Restored, r.Ms)
		default:
			p("Tried to revert %d changes to get back to %s; some failed.\n", r.Total, r.Restored)
		}
		changes(r.Changes)
		for _, x := range r.Failed {
			p("  ! %s\n", strconv.Quote(x))
		}
	case *ListResult:
		if r.Total == 0 {
			p("Nothing saved yet. Try: oops save <folder>\n")
		}
		for _, m := range r.Snaps {
			t, _ := time.Parse(time.RFC3339, m.When)
			note := m.Msg
			if note != "" {
				note = "  " + note
			}
			root := m.Root
			if m.Scope != "" {
				root += "/" + m.Scope
			}
			p("%s  %s  %-4s  %7d files  %9s  %s%s\n", m.ID, t.Format("2006-01-02 15:04:05"), m.Kind, m.Files, human(m.Bytes), root, note)
		}
	case *CleanResult:
		if r.DryRun {
			p("Would drop %d snapshots and free %s. Add --yes to do it.\n", r.Dropped, human(r.Freed))
		} else {
			p("Dropped %d snapshots, freed %s.\n", r.Dropped, human(r.Freed))
		}
	}
	return b.String()
}

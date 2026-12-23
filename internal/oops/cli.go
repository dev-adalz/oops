// oops: instant undo for anything an AI agent does to your files.
package oops

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "0.5.0"

const help = `oops - instant undo for anything an AI agent does to your files

When something went wrong
  oops undo [path]                 go back to the last save, or to before the
                                   agent started, whichever is newer
  oops undo --agent [path]         undo only what the agent did, keep your edits
  oops undo --session [path]       undo everything since the agent started
  oops find NAME                   find a lost file in any snapshot
  oops redo [path]                 reverse the last undo
  oops ui                          see a timeline and click to go back

Before something goes wrong
  oops save [path] [-m note]       remember how a file or folder looks right now
  oops protect [folder]            always watch a folder while agents work
  oops protect --remove folder     stop watching it
  oops setup claude                snapshot around every Claude Code step
  oops setup pi                    the same for the pi coding agent
  oops vault                       keep copies where agents cannot delete them

Also
  oops diff [path]                 what changed
  oops run [folder] -- command     save, run a command, report what it changed
  oops list [path]                 saved snapshots, newest first
  oops clean [--keep N] [--yes]    free space now (it also tidies up daily)
  oops recover                     rebuild oops's storage from the vault
  oops demo                        watch a disaster and a rescue, safely
  oops guide | setup | mcp         for AI agents
  oops completion bash|zsh|fish    print tab-completion script for your shell

Options
  --id ID              undo/diff/redo: use this snapshot
  --dry-run            undo/redo/setup: show what would happen
  --keep-new           undo: do not remove files created since
  --exclude NAME       save/run: leave out a name or glob (repeatable)
  --limit N            max paths to print (default 40, 0 = all)
  --max-size SIZE      refuse to copy more than this (default 20GB)
  --max-files N        refuse folders with more items (default 5000000)
  --json / --text      output format (JSON is automatic when not a terminal)

Exit codes: 0 ok, 1 error, 2 bad usage, 3 not found, 4 too big, 5 partly done
`

const guide = `oops gives you undo for any file or folder, including what shell commands do.

1. Before changing, moving or deleting a user's files:  oops save <path>
   It is cheap to repeat: unchanged files are not read or copied again.
2. After the work:  oops diff <path>
   Check that only what you intended changed.
3. If something is wrong, pick the narrowest fix:
     oops undo <file or folder>    everything under it, the user's edits included
     oops undo --agent             only agent changes, user's edits stay (needs
                                   oops setup claude or oops setup pi)
     oops find <name>              then: oops undo <path> --id <id>
   Add --dry-run if unsure, --keep-new to keep files created since.
   oops redo reverses an undo.

Output is one JSON object. "ok": false comes with "error", "message", "hint";
follow the hint. If "not_protected" is present, those paths have no backup.
Tell the user about anything listed under "kept_yours" or "failed".
Never run "oops clean", "oops protect --remove" or "oops setup" unless asked.
`

type args struct {
	pos     []string
	cmd     []string
	flags   map[string]string
	exclude []string
}

var boolFlags = map[string]bool{"json": true, "text": true, "dry-run": true, "keep-new": true, "yes": true,
	"agent": true, "session": true, "remove": true, "no-open": true, "fast": true}

var allowed = map[string]string{
	"save": "m exclude max-size max-files", "run": "m exclude max-size max-files limit",
	"diff": "id limit", "undo": "id limit dry-run keep-new agent session max-size max-files",
	"redo": "id limit dry-run max-size max-files", "list": "limit", "clean": "keep yes",
	"find": "limit", "protect": "remove max-size max-files", "recover": "", "setup": "dry-run remove",
	"ui": "no-open port", "demo": "fast", "completion": "",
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
		b, err := parseSize(v)
		if err != nil {
			return l, usage("--max-size needs a size like 500MB or 100GB")
		}
		l.Bytes = b
	}
	return l, nil
}

func parseSize(v string) (int64, error) {
	up := strings.TrimSuffix(strings.ToUpper(v), "B")
	mul := 1.0
	if i := strings.IndexAny(up, "KMGT"); i >= 0 && i == len(up)-1 {
		mul = map[byte]float64{'K': 1e3, 'M': 1e6, 'G': 1e9, 'T': 1e12}[up[i]]
		up = up[:i]
	}
	f, err := strconv.ParseFloat(up, 64)
	if err != nil || !(f > 0 && f*mul < 9e18) {
		return 0, errors.New("bad size")
	}
	return int64(f * mul), nil
}

func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 && f.Name() != os.DevNull
}

// Main runs the oops command and returns its exit code.
func Main() int { return cli(os.Args[1:], os.Stdin, os.Stdout, os.Stderr) }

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
	case "completion":
		return completionCmd(argv[1:], text, stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, help)
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, version)
		return 0
	case "guide":
		fmt.Fprint(stdout, guide)
		return 0
	case "vault":
		if err := vaultCmd(argv[1:]); err != nil {
			return report(nil, err, true, stdout, stderr)
		}
		return 0
	case "tidy": // started in the background by autoTidy
		if _, err := doClean(-1, true, false); err != nil {
			return 1
		}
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
	switch name {
	case "setup":
		msg := setupText()
		switch dry, remove := a.flags["dry-run"] != "", a.flags["remove"] != ""; a.path() {
		case "":
		case "claude":
			msg, err = setupClaude(dry, remove)
		case "pi":
			msg, err = setupPi(dry, remove)
		default:
			err = usage("setup knows about: claude, pi")
		}
		if err == nil {
			fmt.Fprint(stdout, msg)
			return 0
		}
		return report(nil, err, text, stdout, stderr)
	case "ui":
		port, err := a.num("port", 0)
		if err == nil {
			err = runUI(a.flags["no-open"] == "", port, stdout)
		}
		return report(nil, err, text, stdout, stderr)
	case "demo":
		pause := 700 * time.Millisecond
		if a.flags["fast"] != "" {
			pause = 0
		}
		if err := runDemo(stdout, pause); err != nil {
			return report(nil, err, text, stdout, stderr)
		}
		return 0
	}
	v, err := dispatch(name, a)
	return report(v, err, text, stdout, stderr)
}

func completionCmd(args []string, text bool, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		return report(nil, usage("usage: oops completion bash|zsh|fish"), text, stdout, stderr)
	}
	var script string
	switch args[0] {
	case "bash":
		script = bashCompletion()
	case "zsh":
		script = zshCompletion()
	case "fish":
		script = fishCompletion()
	default:
		return report(nil, usage("unknown shell "+args[0]+" (supported: bash, zsh, fish)"), text, stdout, stderr)
	}
	fmt.Fprint(stdout, script)
	return 0
}

func completionCommands() []string {
	seen := map[string]bool{}
	var names []string
	for name := range allowed {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	for _, name := range []string{"help", "version", "guide", "vault", "mcp"} {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func completionFlags(name string) []string {
	seen := map[string]bool{}
	var flags []string
	for _, f := range strings.Fields(allowed[name]) {
		if !seen[f] {
			seen[f] = true
			if len(f) == 1 {
				flags = append(flags, "-"+f, "--"+f)
			} else {
				flags = append(flags, "--"+f)
			}
		}
	}
	for _, f := range []string{"json", "text"} {
		if !seen[f] {
			seen[f] = true
			flags = append(flags, "--"+f)
		}
	}
	sort.Strings(flags)
	return flags
}

func bashCompletion() string {
	var b strings.Builder
	b.WriteString("_oops_completion() {\n  local cur cmd\n  COMPREPLY=()\n  cur=\"${COMP_WORDS[COMP_CWORD]}\"\n")
	b.WriteString("  if (( COMP_CWORD == 1 )); then\n    COMPREPLY=( $(compgen -W \"")
	b.WriteString(strings.Join(completionCommands(), " "))
	b.WriteString("\" -- \"$cur\") )\n    return\n  fi\n  cmd=\"${COMP_WORDS[1]}\"\n")
	b.WriteString("  if [[ \"$cur\" != -* ]]; then\n    return # \"-o default\" below completes file names\n  fi\n")
	b.WriteString("  case \"$cmd\" in\n")
	for _, name := range completionCommands() {
		flags := completionFlags(name)
		if len(flags) == 0 {
			continue
		}
		fmt.Fprintf(&b, "    %s) COMPREPLY=( $(compgen -W \"%s\" -- \"$cur\") ) ;;\n", name, strings.Join(flags, " "))
	}
	b.WriteString("  esac\n}\ncomplete -o default -F _oops_completion oops\n")
	return b.String()
}

func zshCompletion() string {
	var b strings.Builder
	b.WriteString("#compdef oops\n_oops() {\n  local -a commands\n  if (( CURRENT == 2 )); then\n    commands=(")
	b.WriteString(strings.Join(completionCommands(), " "))
	b.WriteString(")\n    compadd -- $commands\n    return\n  fi\n")
	b.WriteString("  if [[ $PREFIX != -* ]]; then\n    _files\n    return\n  fi\n")
	b.WriteString("  case $words[2] in\n")
	for _, name := range completionCommands() {
		flags := completionFlags(name)
		if len(flags) == 0 {
			continue
		}
		fmt.Fprintf(&b, "    %s) compadd -- %s ;;\n", name, strings.Join(flags, " "))
	}
	b.WriteString("  esac\n}\ncompdef _oops oops\n")
	return b.String()
}

func fishCompletion() string {
	var b strings.Builder
	b.WriteString("complete -c oops -f -n '__fish_use_subcommand' -a '")
	b.WriteString(strings.Join(completionCommands(), " "))
	b.WriteString("'\n")
	for _, name := range completionCommands() {
		for _, flag := range completionFlags(name) {
			if strings.HasPrefix(flag, "--") {
				fmt.Fprintf(&b, "complete -c oops -f -n '__fish_seen_subcommand_from %s' -l %s\n", name, strings.TrimPrefix(flag, "--"))
			} else {
				fmt.Fprintf(&b, "complete -c oops -f -n '__fish_seen_subcommand_from %s' -s %s\n", name, strings.TrimPrefix(flag, "-"))
			}
		}
		fmt.Fprintf(&b, "complete -c oops -F -n '__fish_seen_subcommand_from %s; and not string match -q -- \"-*\" (commandline -ct)'\n", name)
	}
	return b.String()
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
		o := undoOpts{path: a.path(), id: a.flags["id"], redo: name == "redo",
			dry: a.flags["dry-run"] != "", keepNew: a.flags["keep-new"] != "", limit: limit, lim: lim}
		agent, session := a.flags["agent"] != "", a.flags["session"] != ""
		if (agent || session) && o.id != "" || agent && session {
			return nil, usage("use only one of --id, --agent and --session")
		}
		if agent || session {
			return undoSession("", agent, o)
		}
		if name == "redo" {
			return redoGroup(o)
		}
		return doUndo(o)
	case "find":
		return doFind(a.path(), limit)
	case "protect":
		if a.flags["remove"] != "" && a.path() == "" {
			return nil, usage("name the folder to stop protecting")
		}
		return doProtect(a.path(), a.flags["remove"] != "", lim)
	case "recover":
		return doRecover()
	case "list":
		return doList(a.path(), limit)
	case "clean":
		keep, err := a.num("keep", -1)
		if err != nil {
			return nil, err
		}
		return doClean(keep, a.flags["yes"] != "", true)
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
	if u, ok := v.(*SessionUndo); ok && !u.OK {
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
			p("Nothing to do, it already matches %s. Still missing something? Try: oops find NAME\n", r.Restored)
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
	case *SessionUndo:
		for _, u := range r.Undone {
			p("%s\n%s", u.Root, prose(u))
		}
		if len(r.Undone) == 0 && r.KeptN == 0 {
			p("Nothing to undo in that session.\n")
		}
		if r.KeptN > 0 {
			p("Left alone, because you changed these too:\n")
			for _, x := range r.Kept {
				p("  = %q\n", x)
			}
		}
	case *FindResult:
		for _, f := range r.Files {
			state := "missing now"
			if f.Exists {
				state = "still there"
			}
			t, _ := time.Parse(time.RFC3339, f.When)
			p("%s  %s  %-11s  %q\n", f.ID, t.Format("2006-01-02 15:04:05"), state, f.Path)
		}
		if n := r.Total - len(r.Files); n > 0 {
			p("... and %d more\n", n)
		}
		p("%s\n", r.Hint)
	case *ProtectResult:
		if len(r.Protected) == 0 {
			p("No folders are protected yet. Try: oops protect ~/Documents\n")
		} else {
			p("Backed up around every agent step:\n")
		}
		for _, x := range r.Protected {
			p("  %q\n", x)
		}
	case *RecoverResult:
		if js, err := json.Marshal(r); err == nil {
			p("%s\n", js)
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
			p("Would drop %d of %d snapshots and free %s. Add --yes to do it.\n", r.Dropped, r.Dropped+r.Kept, human(r.Freed))
		} else {
			p("Dropped %d snapshots, kept %d, freed %s.\n", r.Dropped, r.Kept, human(r.Freed))
		}
	}
	return b.String()
}

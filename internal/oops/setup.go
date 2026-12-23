package oops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
)

func exePath() string {
	exe, err := os.Executable()
	if err != nil {
		return "oops"
	}
	return exe
}

const hookMatcher = `^(Bash|PowerShell|Write|Edit|MultiEdit|NotebookEdit|mcp__(?!oops__).*(write|edit|delete|remove|move|create|rename|copy).*)$`

func setupText() string {
	exe := exePath()
	q, _ := json.Marshal(exe)
	return fmt.Sprintf(`Claude Code, in one step (changes ~/.claude/settings.json, keeps a copy):
  oops setup claude             undo tools plus a snapshot around every step
  oops setup claude --dry-run   show the change without making it
  oops setup claude --remove    take it out again

pi, in one step (adds one file to ~/.pi/agent/extensions):
  oops setup pi                 a snapshot around every step

Other MCP agents: add this to their server config
  {"mcpServers": {"oops": {"command": %s, "args": ["mcp"]}}}

Any agent that can run commands: give it the output of
  oops guide
`, q)
}

func claudeDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".claude")
}

func claudeSettings() string { return realPath(filepath.Join(claudeDir(), "settings.json")) }

// nextSteps suggests folders to protect. Skills sit outside the project, so a
// script that changes them would go unnoticed. Several agents share the ones in
// ~/.agents. The rest of Claude's folder is not suggested: it holds
// transcripts, which are written to all the time.
func nextSteps() string {
	msg := "Worth doing next:\n  oops protect ~/Documents\n"
	home, _ := os.UserHomeDir()
	done := protectedList()
	title := "And your skills:\n"
	for _, d := range []string{filepath.Join(claudeDir(), "skills"), filepath.Join(home, ".agents", "skills")} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			continue
		}
		abs, err := absPath(d)
		if err != nil || slices.Contains(done, abs) {
			continue
		}
		done = append(done, abs) // one may be a link to the other
		msg += title + "  oops protect \"" + d + "\"\n"
		title = ""
	}
	return msg
}

func isOurs(group any) bool {
	g, _ := group.(map[string]any)
	hs, _ := g["hooks"].([]any)
	for _, h := range hs {
		m, _ := h.(map[string]any)
		c, _ := m["command"].(string)
		a, _ := m["args"].([]any)
		base := strings.TrimSuffix(filepath.Base(strings.ReplaceAll(c, `\`, "/")), ".exe")
		if (base == "oops" || c == exePath()) && len(a) == 1 && a[0] == "hook" {
			return true
		}
	}
	return false
}

func setupClaude(dry, remove bool) (string, error) {
	p := claudeSettings()
	raw, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	cfg := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&cfg); err != nil {
			return "", fail("error", p+" is not valid JSON: "+err.Error(), "fix it first; nothing was changed")
		}
	}
	hooks, ok := cfg["hooks"].(map[string]any)
	if !ok {
		if cfg["hooks"] != nil {
			return "", fail("error", "unexpected \"hooks\" in "+p, "nothing was changed")
		}
		hooks = map[string]any{}
	}
	for _, ev := range []string{"PreToolUse", "PostToolUse", "PostToolUseFailure"} {
		old, ok := hooks[ev].([]any)
		if !ok && hooks[ev] != nil {
			return "", fail("error", "unexpected hooks."+ev+" in "+p, "nothing was changed")
		}
		kept := []any{}
		for _, g := range old {
			if !isOurs(g) {
				kept = append(kept, g)
			}
		}
		if !remove {
			kept = append(kept, map[string]any{"matcher": hookMatcher, "hooks": []any{map[string]any{
				"type": "command", "command": exePath(), "args": []any{"hook"}, "timeout": json.Number("120")}}})
		}
		if len(kept) > 0 {
			hooks[ev] = kept
		} else {
			delete(hooks, ev)
		}
	}
	if len(hooks) > 0 {
		cfg["hooks"] = hooks
	} else {
		delete(cfg, "hooks")
	}
	// Append or swap only the hooks key so the rest of the file stays as the
	// user wrote it.
	out, err := replaceKey(raw, "hooks", cfg["hooks"])
	if err != nil {
		return "", err
	}
	var check map[string]any
	d := json.NewDecoder(bytes.NewReader(out))
	d.UseNumber()
	if err := d.Decode(&check); err != nil || !sameJSON(check, cfg) {
		return "", fail("error", "could not edit "+p+" safely", "nothing was changed")
	}
	mcp := []string{"mcp", "add", "--scope", "user", "oops", "--", exePath(), "mcp"}
	if remove {
		mcp = []string{"mcp", "remove", "--scope", "user", "oops"}
	}
	if dry {
		js, _ := json.MarshalIndent(cfg["hooks"], "", "  ")
		return fmt.Sprintf("Would set \"hooks\" in %s to:\n%s\nand run: claude %s\n", p, js, strings.Join(mcp, " ")), nil
	}
	var msg strings.Builder
	if !bytes.Equal(raw, out) {
		if len(raw) > 0 {
			bak := p + ".before-oops"
			if _, err := os.Stat(bak); os.IsNotExist(err) {
				if err := os.WriteFile(bak, raw, 0600); err != nil {
					return "", err
				}
				fmt.Fprintf(&msg, "Copy of your old settings: %s\n", bak)
			}
		}
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			return "", err
		}
		mode := os.FileMode(0600)
		if fi, err := os.Stat(p); err == nil {
			mode = fi.Mode().Perm()
		}
		tmp := p + ".tmp" + randHex(4)
		if err := os.WriteFile(tmp, out, mode); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, p); err != nil {
			os.Remove(tmp)
			return "", err
		}
	}
	fmt.Fprintf(&msg, "Hooks %s in %s\n", map[bool]string{false: "added", true: "removed"}[remove], p)
	if !remove {
		exec.Command("claude", "mcp", "remove", "--scope", "user", "oops").Run() // replace an older entry
	}
	if o, err := exec.Command("claude", mcp...).CombinedOutput(); err != nil {
		fmt.Fprintf(&msg, "Could not run `claude %s` (%s). Run it yourself.\n", strings.Join(mcp, " "), strings.TrimSpace(string(o)))
	} else {
		fmt.Fprintf(&msg, "MCP tools %s\n", map[bool]string{false: "added", true: "removed"}[remove])
	}
	if !remove {
		msg.WriteString("New Claude Code sessions are covered. " + nextSteps())
	}
	return msg.String(), nil
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	var p, q any
	json.Unmarshal(x, &p)
	json.Unmarshal(y, &q)
	return reflect.DeepEqual(p, q)
}

// replaceKey sets, adds or (v == nil) removes one top-level key of a JSON
// object, leaving every other byte alone.
func replaceKey(raw []byte, key string, v any) ([]byte, error) {
	var val []byte
	if v != nil {
		var b bytes.Buffer
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		e.SetIndent("  ", "  ")
		if err := e.Encode(v); err != nil {
			return nil, err
		}
		val = bytes.TrimSpace(b.Bytes())
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		if v == nil {
			return raw, nil
		}
		return []byte(fmt.Sprintf("{\n  %q: %s\n}\n", key, val)), nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	prevEnd := int(d.InputOffset()) // just after "{" or after the previous value
	open := prevEnd
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, err
		}
		var x json.RawMessage
		if err := d.Decode(&x); err != nil {
			return nil, err
		}
		end := int(d.InputOffset())
		if k == key {
			if v != nil {
				return bytes.Join([][]byte{raw[:end-len(x)], val, raw[end:]}, nil), nil
			}
			rest := raw[end:]
			if prevEnd == open { // first key: take the comma after it
				if t := bytes.TrimLeft(rest, " \t\r\n"); len(t) > 0 && t[0] == ',' {
					rest = t[1:]
				}
			}
			return append(append([]byte{}, raw[:prevEnd]...), rest...), nil
		}
		prevEnd = end
	}
	if v == nil {
		return raw, nil
	}
	comma := ","
	if prevEnd == open {
		comma = ""
	}
	tail := raw[prevEnd:]
	if !bytes.HasPrefix(tail, []byte("\n")) {
		tail = append([]byte("\n"), tail...)
	}
	return []byte(fmt.Sprintf("%s%s\n  %q: %s%s", raw[:prevEnd], comma, key, val, tail)), nil
}

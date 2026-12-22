package oops

import (
	"bytes"
	"strings"
	"testing"
)

func TestCompletionScriptsIncludeEveryAllowedCommand(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "fish"} {
		var out, errOut bytes.Buffer
		if code := cli([]string{"completion", shell}, nil, &out, &errOut); code != 0 {
			t.Fatalf("completion %s exited %d, stderr %q", shell, code, errOut.String())
		}
		for command := range allowed {
			if !strings.Contains(out.String(), command) {
				t.Errorf("completion %s output missing allowed command %q", shell, command)
			}
		}
		if shell == "bash" {
			for _, flag := range []string{"--id", "--dry-run", "--keep-new", "--agent", "--json"} {
				if !strings.Contains(out.String(), flag) {
					t.Errorf("bash completion missing flag %q", flag)
				}
			}
		}
	}
}

func TestCompletionFallsBackToFilesForNonOptionWords(t *testing.T) {
	cases := map[string][]string{
		"bash": {
			"if [[ \"$cur\" != -* ]]; then",
			"complete -o default -F _oops_completion oops",
		},
		"zsh": {
			"if [[ $PREFIX != -* ]]; then",
			"_files",
		},
		"fish": {
			"complete -c oops -F -n '__fish_seen_subcommand_from undo; and not string match -q -- \"-*\" (commandline -ct)'",
		},
	}
	for shell, wantParts := range cases {
		var out, errOut bytes.Buffer
		if code := cli([]string{"completion", shell}, nil, &out, &errOut); code != 0 {
			t.Fatalf("completion %s exited %d, stderr %q", shell, code, errOut.String())
		}
		for _, want := range wantParts {
			if !strings.Contains(out.String(), want) {
				t.Errorf("completion %s output missing file fallback %q", shell, want)
			}
		}
	}
}

func TestCompletionRejectsUnknownShell(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := cli([]string{"completion", "powershell"}, nil, &out, &errOut); code != 2 {
		t.Fatalf("unknown shell exited %d, want 2", code)
	}
	if !strings.Contains(out.String(), "unknown shell powershell") {
		t.Fatalf("unknown shell error not clear: %q", out.String())
	}
}

func TestHelpMentionsCompletion(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := cli([]string{"help"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("help exited %d", code)
	}
	if !strings.Contains(out.String(), "oops completion bash|zsh|fish") {
		t.Fatalf("help does not mention completion")
	}
}

// Bash completes file names itself. Listing them in the script would split
// names at spaces.
func TestBashCompletionLeavesFileNamesToBash(t *testing.T) {
	if s := bashCompletion(); strings.Contains(s, "compgen -f") {
		t.Fatalf("the script lists files itself:\n%s", s)
	}
}

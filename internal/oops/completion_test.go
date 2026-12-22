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

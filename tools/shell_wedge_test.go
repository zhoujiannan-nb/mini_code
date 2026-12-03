//go:build windows

package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestExecOpenParenSettlesWithSyntaxError(t *testing.T) {
	tool := newShellTool(t, t.TempDir(), 30)
	call := startAsync(t, tool, map[string]interface{}{
		"command": "if 1==1 (",
		"timeout": 1,
	})
	if !call.Job.Wait(context.Background(), 5*time.Second) {
		t.Fatalf("job wedged as running: %+v", call.Job.Snapshot())
	}
	out := call.Job.Output(false)
	if !strings.Contains(out, "ParserError") && !strings.Contains(out, "exit code: 1") {
		t.Fatalf("expected a parse-error result, got: %s", out)
	}
}

func TestExecTrailingCaretSettlesFast(t *testing.T) {
	tool := newShellTool(t, t.TempDir(), 30)
	call := startAsync(t, tool, map[string]interface{}{
		"command": "echo hi ^",
		"timeout": 1,
	})
	if !call.Job.Wait(context.Background(), 5*time.Second) {
		t.Fatalf("job wedged as running: %+v", call.Job.Snapshot())
	}
}

func TestPersistentShellMultilineQuotedStillWorks(t *testing.T) {
	tool := newShellTool(t, t.TempDir(), 30)
	out := execCmd(t, tool, "echo \"hello\nworld\"")
	if strings.Contains(out, "[exit code:") {
		t.Fatalf("multiline quoted command failed: %s", out)
	}
	if !strings.Contains(out, "world") {
		t.Fatalf("multiline output lost: %s", out)
	}
}

func TestCmdInlineBalanced(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{`ssh host "grep -r version ~/x; echo ---"`, true},
		{`echo "a & b" && echo c`, true},
		{`if 1==1 (`, false},
		{"if 1==1 (\necho hi\n)", true},
		{"echo hi ^", false},
		{"type a ^\nb", false},
		{"echo hi ^^\n", true},
		{"echo \"hello\nworld\"", false},
		{`echo ok`, true},
		{`echo "unclosed`, true},
	}
	for _, c := range cases {
		if got := cmdInlineBalanced(c.in); got != c.want {
			t.Errorf("cmdInlineBalanced(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
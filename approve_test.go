package main

import (
	"context"
	"strings"
	"testing"
)

func TestRunToolApprovalDenied(t *testing.T) {
	called := false
	out := runTool(context.Background(), "run_command", `{"command":"echo hi"}`, func(string) bool {
		called = true
		return false
	})
	if !called {
		t.Fatal("approver was not asked")
	}
	if !strings.Contains(out, "用户拒绝") {
		t.Fatalf("denial not reported as tool result: %q", out)
	}
}

func TestRunToolApprovalAllowed(t *testing.T) {
	out := runTool(context.Background(), "run_command", `{"command":"echo hi"}`, func(string) bool {
		return true
	})
	if !strings.Contains(out, "exit=0") || !strings.Contains(out, "hi") {
		t.Fatalf("approved command did not run: %q", out)
	}
}

func TestRunToolReadFileIgnoresApproval(t *testing.T) {
	skipWithoutBigFile(t)
	out := runTool(context.Background(), "read_file", `{"path":"big-file.txt","offset":1,"limit":1}`, func(string) bool {
		t.Error("read_file must not ask for approval")
		return false
	})
	if !strings.Contains(out, "showing 1-1") {
		t.Fatalf("read_file failed: %q", out)
	}
}

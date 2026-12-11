package main

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

func TestWindowsInterruptTerminatesHiddenChild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ping.exe", "-t", "127.0.0.1")
	hideWindow(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	interrupt(cmd)
	var exitErr *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exitErr) || ctx.Err() != nil {
		t.Fatalf("interrupt did not terminate the hidden process: %v (context: %v)", err, ctx.Err())
	}
}

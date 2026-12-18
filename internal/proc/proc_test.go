package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func shortGrace(t *testing.T) {
	old := GracePeriod
	GracePeriod = 200 * time.Millisecond
	t.Cleanup(func() { GracePeriod = old })
}

func TestRunCollectsOutputAndFeedsStdin(t *testing.T) {
	res, err := Run(context.Background(), exec.Command("/bin/sh", "-c", "tr a-z A-Z; echo diag >&2"), strings.NewReader("secret prompt"), 1<<10)
	if err != nil || string(res.Stdout) != "SECRET PROMPT" || string(res.Stderr) != "diag\n" {
		t.Fatalf("stdout=%q stderr=%q err=%v", res.Stdout, res.Stderr, err)
	}
}

func TestRunReportsExitStatus(t *testing.T) {
	_, err := Run(context.Background(), exec.Command("/bin/sh", "-c", "exit 3"), nil, 1<<10)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("exit status lost: %v", err)
	}
}

func TestRunBoundsOutput(t *testing.T) {
	res, err := Run(context.Background(), exec.Command("/bin/sh", "-c", "head -c 100000 /dev/zero; head -c 200000 /dev/zero >&2"), nil, 1000)
	if !errors.Is(err, ErrOutputTooLarge) || len(res.Stdout) != 1000 || len(res.Stderr) != stderrLimit {
		t.Fatalf("stdout=%d stderr=%d err=%v", len(res.Stdout), len(res.Stderr), err)
	}
}

func TestCancelAsksPolitelyFirst(t *testing.T) {
	shortGrace(t)
	marker := filepath.Join(t.TempDir(), "terminated")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := Run(ctx, exec.Command("/bin/sh", "-c", "trap 'touch "+marker+"; exit 0' TERM; while :; do sleep 0.02; done"), nil, 1<<10)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled run returned %v", err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatal("program did not receive SIGTERM")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("cancellation took %v", took)
	}
}

func TestCancelKillsAProgramThatIgnoresSIGTERM(t *testing.T) {
	shortGrace(t)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Run(ctx, exec.Command("/bin/sh", "-c", "trap '' TERM; while :; do sleep 0.02; done"), nil, 1<<10)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

// A program that leaves a child behind holding its stdout (the CLI behind
// sudo) must not hold the call until that child finishes.
func TestOrphanHoldingThePipeDoesNotBlock(t *testing.T) {
	shortGrace(t)
	start := time.Now()
	res, err := Run(context.Background(), exec.Command("/bin/sh", "-c", "echo answer; sleep 30 & exit 0"), nil, 1<<10)
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("orphan held the pipe for %v", took)
	}
	if !strings.HasPrefix(string(res.Stdout), "answer") {
		t.Fatalf("output before exit lost: %q err=%v", res.Stdout, err)
	}
}

func TestAlreadyCancelledContextStartsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	marker := filepath.Join(t.TempDir(), "started")
	if _, err := Run(ctx, exec.Command("/bin/sh", "-c", "touch "+marker), nil, 1<<10); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("program started after cancellation")
	}
}

// A descendant that inherited stdin and never reads it must not hold Run
// once the program itself has exited, however large the input.
func TestUnreadInputHeldByADescendantDoesNotBlock(t *testing.T) {
	shortGrace(t)
	start := time.Now()
	input := strings.NewReader(strings.Repeat("x", 1<<20)) // far beyond a pipe's buffer
	// sh gives a background command /dev/null as stdin before its own
	// redirections, so the pipe is kept on fd 3 for the descendant.
	res, err := Run(context.Background(), exec.Command("/bin/sh", "-c", "exec 3<&0; sleep 5 <&3 >/dev/null 2>&1 3<&- & echo started"), input, 1<<10)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("unread input held Run for %v", took)
	}
	if err != nil || !strings.HasPrefix(string(res.Stdout), "started") {
		t.Fatalf("out=%q err=%v", res.Stdout, err)
	}
}

func TestInputReachesTheProgramWhole(t *testing.T) {
	input := strings.Repeat("Hallo Welt\n", 50000) // ~550 KB through the pipe
	res, err := Run(context.Background(), exec.Command("/bin/sh", "-c", "wc -c"), strings.NewReader(input), 1<<10)
	if err != nil || strings.TrimSpace(string(res.Stdout)) != fmt.Sprint(len(input)) {
		t.Fatalf("out=%q err=%v", res.Stdout, err)
	}
}

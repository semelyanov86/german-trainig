package slots

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func quiet() *log.Logger { return log.New(io.Discard, "", 0) }

// Every call is its own process with its own Pool, so the limit has to hold
// between pools that share nothing but the directory.
func TestLimitHoldsAcrossPools(t *testing.T) {
	dir := t.TempDir()
	var running, peak, done int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := New(dir, "stt", 2, quiet()).Acquire(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			now := atomic.AddInt32(&running, 1)
			for {
				p := atomic.LoadInt32(&peak)
				if now <= p || atomic.CompareAndSwapInt32(&peak, p, now) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			atomic.AddInt32(&running, -1)
			atomic.AddInt32(&done, 1)
			release()
			release() // a second release must not free somebody else's slot
		}()
	}
	wg.Wait()
	if peak != 2 || done != 12 {
		t.Fatalf("peak=%d done=%d, want 2 and 12", peak, done)
	}
}

func TestPoolsOfDifferentServicesDoNotShareSlots(t *testing.T) {
	dir := t.TempDir()
	releaseSTT, err := New(dir, "stt", 1, quiet()).Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSTT()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	releaseTTS, err := New(dir, "tts", 1, quiet()).Acquire(ctx)
	if err != nil {
		t.Fatalf("the synthesis slot waited for recognition: %v", err)
	}
	releaseTTS()
}

func TestWaitingEndsWithTheContext(t *testing.T) {
	dir := t.TempDir()
	pool := New(dir, "tts", 1, quiet())
	release, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []*Pool{pool, New(dir, "tts", 1, quiet())} {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		if _, err := p.Acquire(ctx); err == nil {
			t.Fatal("a second slot was handed out")
		}
		cancel()
	}
	release()
	again, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// A directory that cannot hold lock files must not cost the caller the turn:
// the limit then holds inside this call alone, and the log says so once.
func TestUnusableDirectoryKeepsTheLimitInsideTheCall(t *testing.T) {
	var out bytes.Buffer
	pool := New(filepath.Join(t.TempDir(), "missing"), "stt", 1, log.New(&out, "", 0))
	for i := 0; i < 2; i++ {
		release, err := pool.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		if _, err := pool.Acquire(ctx); err == nil {
			t.Fatal("no limit at all without the lock files")
		}
		cancel()
		release()
	}
	if strings.Count(out.String(), "WARN") != 1 {
		t.Fatalf("log: %q", out.String())
	}
}

func TestLockFilesArePrivateAndSymlinksRefused(t *testing.T) {
	dir := t.TempDir()
	release, err := New(dir, "stt", 1, quiet()).Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("%v %v", files, err)
	}
	if info, err := os.Stat(files[0]); err != nil || info.Mode().Perm() != 0600 || info.Size() != 0 {
		t.Fatalf("%v %v", info, err)
	}

	planted := t.TempDir()
	target := filepath.Join(planted, "target")
	if err := os.Symlink(target, filepath.Join(planted, filepath.Base(files[0]))); err != nil {
		t.Fatal(err)
	}
	release, err = New(planted, "stt", 1, quiet()).Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := os.Stat(target); err == nil {
		t.Fatal("the lock followed a symlink")
	}
}

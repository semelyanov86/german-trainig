// Package slots bounds how many requests to one shared service run at the same
// time, across every call on this machine.
//
// Asterisk starts one process per call, so a semaphore in memory would only
// limit a call against itself. A slot is therefore a lock file: flock works
// between processes, and the kernel gives the slot back when its holder dies,
// however it dies.
package slots

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"german-trainer/internal/httpx"
)

// pollEvery is how often a waiter looks for a free slot. A request holds its
// slot for tenths of a second (recognition) to seconds (synthesis).
const pollEvery = 25 * time.Millisecond

// Pool hands out the slots of one service.
type Pool struct {
	dir, name string
	size      int
	local     chan struct{} // the same limit inside this process
	logger    *log.Logger
	warned    sync.Once
}

// New returns the pool of the service called name: size slots, shared by every
// process that uses the same dir and name. An empty dir means the system's
// temporary directory.
func New(dir, name string, size int, logger *log.Logger) *Pool {
	if dir == "" {
		dir = os.TempDir()
	}
	if size < 1 {
		size = 1
	}
	return &Pool{dir: dir, name: name, size: size, local: make(chan struct{}, size), logger: logger}
}

// Acquire waits for a free slot until ctx is done. release gives the slot back
// and may be called more than once. Where the lock files cannot be used, the
// limit holds inside this process alone: a full disk or a wrong owner must not
// cost the caller an answer.
func (p *Pool) Acquire(ctx context.Context) (release func(), err error) {
	select {
	case p.local <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	file, err := p.lock(ctx)
	if err != nil {
		if ctx.Err() != nil {
			<-p.local
			return nil, ctx.Err()
		}
		p.warned.Do(func() {
			p.logger.Printf("WARN the limit of %d %s requests holds for this call only: %v", p.size, p.name, err)
		})
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if file != nil {
				httpx.Close(file) // closing the descriptor drops its lock
			}
			<-p.local
		})
	}, nil
}

func (p *Pool) lock(ctx context.Context) (*os.File, error) {
	for {
		for i := 0; i < p.size; i++ {
			file, err := tryLock(filepath.Join(p.dir, fmt.Sprintf("%s-slot-%d.lock", p.name, i)))
			if err == nil {
				return file, nil
			}
			if !errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, err
			}
		}
		timer := time.NewTimer(pollEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// tryLock takes one lock file, or fails with EWOULDBLOCK if it is held. A
// symlink planted in its place is refused rather than followed.
func tryLock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		httpx.Close(file)
		return nil, err
	}
	return file, nil
}

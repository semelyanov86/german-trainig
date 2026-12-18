package session

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSessionPermissionsAndCleanup(t *testing.T) {
	root := t.TempDir()
	s, err := New(root, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.TempDir)
	if err != nil || info.Mode().Perm() != 0700 || filepath.Dir(s.TempDir) != root {
		t.Fatal("session directory is not private")
	}
	if history, err := s.ReadHistory(); err != nil || history != "" {
		t.Fatalf("history before the first line: %q %v", history, err)
	}
	if err := s.WriteHistory("User", "личная реплика"); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(s.HistoryFile)
	history, readErr := s.ReadHistory()
	if err != nil || info.Mode().Perm() != 0600 || readErr != nil || history != "User: личная реплика\n" {
		t.Fatal("transcript permissions or content incorrect")
	}
	partial := filepath.Join(s.TempDir, "partial.wav")
	if err := os.WriteFile(partial, []byte("unfinished provider output"), 0644); err != nil {
		t.Fatal(err)
	}
	s.Cleanup()
	if _, err := os.Stat(s.TempDir); !os.IsNotExist(err) {
		t.Fatal("unregistered partial audio survived cleanup")
	}
	if _, err := os.Stat(root); err != nil {
		t.Fatal("cleanup removed the parent directory")
	}
}

func TestHistoryErrorsAreNotAnEmptyConversation(t *testing.T) {
	s, err := New(t.TempDir(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	// A directory where the history file should be: neither write nor read
	// can succeed, and neither may pass for an empty history.
	if err := os.Mkdir(s.HistoryFile, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteHistory("User", "Hallo"); err == nil {
		t.Fatal("failed write reported as written")
	}
	if _, err := s.ReadHistory(); err == nil {
		t.Fatal("unreadable history reported as empty")
	}
	if _, err := New(filepath.Join(t.TempDir(), "missing", "dir"), log.New(io.Discard, "", 0)); err == nil {
		t.Fatal("session created in a directory that does not exist")
	}
}

func TestParallelSessionsKeepToTheirOwnFiles(t *testing.T) {
	root := t.TempDir()
	logger := log.New(io.Discard, "", 0)
	stranger := filepath.Join(root, "other_user_0.wav")
	if err := os.WriteFile(stranger, []byte("not ours"), 0600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	dirs := make(chan string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := New(root, logger)
			if err != nil {
				t.Error(err)
				return
			}
			dirs <- s.TempDir
			wav := filepath.Join(s.TempDir, "user_0.wav") // the same name in every call
			if err := os.WriteFile(wav, []byte(s.TempDir), 0600); err != nil {
				t.Error(err)
			}
			s.Discard(stranger) // not a file of this call: left alone
			s.Discard(wav)
			if _, err := os.Stat(wav); !os.IsNotExist(err) {
				t.Error("own file not discarded")
			}
			s.Cleanup()
		}()
	}
	wg.Wait()
	close(dirs)
	seen := map[string]bool{}
	for d := range dirs {
		if seen[d] {
			t.Fatalf("two calls shared %s", d)
		}
		seen[d] = true
	}
	if _, err := os.Stat(stranger); err != nil {
		t.Fatal("cleanup removed a file of another call")
	}
}

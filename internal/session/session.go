package session

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// Session holds the transient files of one call: the history and every audio
// file of the call live in one private directory, which is also the cleanup
// boundary. Nothing of the call is written to a shared directory such as /tmp,
// where another local user could read it, predict its name or plant a link.
type Session struct {
	ID          string
	HistoryFile string
	TempDir     string
	SpokenRole  string // optional: record only successfully played assistant lines
	logger      *log.Logger
}

// New creates the call's private directory (mode 0700) under historyDir.
// Asterisk writes the recordings into it and reads the replies from it, so the
// AGI process must run as the Asterisk user, as it does in production.
func New(historyDir string, logger *log.Logger) (*Session, error) {
	dir, err := os.MkdirTemp(historyDir, "session_")
	if err != nil {
		return nil, fmt.Errorf("create private session directory: %w", err)
	}
	return &Session{
		ID:          fmt.Sprintf("%d", time.Now().UnixNano()),
		HistoryFile: filepath.Join(dir, "history.txt"),
		TempDir:     dir,
		logger:      logger,
	}, nil
}

// WriteHistory appends one line to the history. A line that did not reach
// the disk is reported, both in the log and to the caller: the post-call
// report is built from this file.
func (s *Session) WriteHistory(speaker, text string) error {
	f, err := os.OpenFile(s.HistoryFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		s.logger.Printf("ERROR writing history: %v", err)
		return err
	}
	_, err = fmt.Fprintf(f, "%s: %s\n", speaker, text)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		s.logger.Printf("ERROR writing history: %v", err)
	}
	return err
}

// ReadHistory returns the history so far. A call that has not written any
// yet has an empty history; any other failure is an error, not an empty
// conversation.
func (s *Session) ReadHistory() (string, error) {
	data, err := os.ReadFile(s.HistoryFile)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		s.logger.Printf("ERROR reading history: %v", err)
		return "", err
	}
	return string(data), nil
}

// Discard removes one file of the call as soon as it is no longer needed: a
// recording once it is transcribed, a reply piece once it played. Cleanup
// still removes whatever is left.
func (s *Session) Discard(path string) {
	if path == "" || filepath.Dir(path) != s.TempDir {
		return // not a file of this call
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.logger.Printf("WARN cannot remove a call file: %v", err)
	}
}

// Cleanup removes the call's directory with everything in it.
func (s *Session) Cleanup() {
	s.logger.Println("Cleaning up session files...")
	if err := os.RemoveAll(s.TempDir); err != nil {
		s.logger.Printf("ERROR cleaning private session: %v", err)
		return
	}
	s.logger.Println("Cleanup complete")
}

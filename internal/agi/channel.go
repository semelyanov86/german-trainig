package agi

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Channel speaks the AGI protocol over the process's stdin/stdout. It is the
// only reader of stdin and the only writer of stdout: every command is written
// and its reply read before the next command goes out, so the two streams can
// never fall out of step. It is not safe for concurrent use.
type Channel struct {
	scanner    *bufio.Scanner
	writer     io.Writer
	logger     *log.Logger
	dead       bool
	diagnostic Diagnostics
	Vars       map[string]string
	// input bounds the wait for a reply, when stdin supports read deadlines
	// (a pollable pipe does). Without them a reply that never comes holds the
	// process, its files and its TTS place for as long as stdin stays open.
	input deadliner
	// deadlines is the same descriptor, fixed at construction: Interrupt
	// uses it from another goroutine, while input belongs to the call's.
	deadlines   deadliner
	interrupted int32
	// hurry is the Unix time in nanoseconds by which every reply must have
	// come since Hurry, 0 before it.
	hurry int64
}

type deadliner interface{ SetReadDeadline(time.Time) error }

// Reply waits. Asterisk answers most commands at once; RECORD FILE and STREAM
// FILE answer when the recording or the playback ends, so their wait is
// derived from the length of the media.
const (
	ReplyTimeout  = 30 * time.Second
	varsTimeout   = 10 * time.Second
	mediaTimeout  = 30 * time.Second // slack on top of the media length
	bytesPerSec8k = 16000            // 8 kHz, 16-bit mono, as the replies are written
)

// Diagnostics contains only fixed command/failure categories and numeric AGI
// fields. It deliberately excludes command arguments and raw replies.
type Diagnostics struct {
	Command     string
	Status      int
	Result      int
	ResultKnown bool
	Disconnect  string
}

// Reply is one AGI reply, parsed. A command that got no reply (the channel was
// already dead, the write failed, stdin ended) returns the zero Reply, whose
// Status is 0.
type Reply struct {
	Status      int // 200 on success, 510/511/520 on an error, 0 without a reply
	Result      int
	ResultKnown bool
	Endpos      int
	EndposKnown bool
	// Note is the parenthesised word of the reply, if any: "hangup",
	// "timeout", "dtmf", "randomerror", "writefile", "waitfor".
	Note string
}

// OK reports a 200 reply carrying a result field.
func (r Reply) OK() bool { return r.Status == 200 && r.ResultKnown }

const (
	// Asterisk answers a malformed command with a multi-line 520 usage text;
	// its framing is bounded so a runaway reply cannot hold the call.
	maxContinuationLines = 256
	maxContinuationBytes = 64 << 10
)

var errTruncatedLine = errors.New("AGI reply line without a line terminator")

// scanLines is bufio.ScanLines without its EOF leniency: a final line with no
// terminator is a reply cut off by a closing pipe, and accepting it could take
// a truncated "200 result=" as a successful command.
func scanLines(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, bytes.TrimSuffix(data[:i], []byte{'\r'}), nil
	}
	if atEOF && len(data) > 0 {
		return 0, nil, errTruncatedLine
	}
	return 0, nil, nil
}

func NewChannel(r io.Reader, w io.Writer, logger *log.Logger) *Channel {
	scanner := bufio.NewScanner(r)
	scanner.Split(scanLines)
	c := &Channel{
		scanner:    scanner,
		writer:     w,
		logger:     logger,
		Vars:       make(map[string]string),
		diagnostic: Diagnostics{Command: "none", Disconnect: "none"},
	}
	if d, ok := r.(deadliner); ok {
		c.input, c.deadlines = d, d
	}
	return c
}

// Interrupt releases a command waiting for its reply and ends the channel:
// the process is terminating. It is the one method that is safe to call from
// another goroutine. On a stdin without read deadlines the wait goes on until
// Asterisk answers or closes the pipe.
func (c *Channel) Interrupt() {
	atomic.StoreInt32(&c.interrupted, 1)
	if c.deadlines == nil {
		return
	}
	if err := c.deadlines.SetReadDeadline(time.Now()); err != nil {
		// The flag still ends the channel at its next command; only a read
		// already waiting goes on until Asterisk answers.
		c.logger.Printf("WARN cannot interrupt the AGI read: %v", err)
	}
}

func (c *Channel) isInterrupted() bool { return atomic.LoadInt32(&c.interrupted) == 1 }

// Hurry gives the reply being waited for, and any later one, at most grace
// more: the caller hung up (SIGHUP), and Asterisk answers a command on a
// hung-up channel at once. A RECORD FILE reply that never comes then no
// longer holds the call, its files and its TTS place for the length of the
// recording. Like Interrupt it is safe to call from another goroutine, and
// a later call (another SIGHUP) never moves the limit back.
func (c *Channel) Hurry(grace time.Duration) {
	limit := time.Now().Add(grace)
	if c.isInterrupted() {
		// Interrupt's immediate deadline must not be pushed back.
		limit = time.Now()
	}
	for {
		earlier := atomic.LoadInt64(&c.hurry)
		if earlier != 0 && earlier <= limit.UnixNano() {
			return
		}
		if atomic.CompareAndSwapInt64(&c.hurry, earlier, limit.UnixNano()) {
			break
		}
	}
	if c.deadlines == nil {
		return
	}
	if err := c.deadlines.SetReadDeadline(limit); err != nil {
		c.logger.Printf("WARN cannot shorten the AGI read: %v", err)
	}
}

func (c *Channel) hurried() (time.Time, bool) {
	n := atomic.LoadInt64(&c.hurry)
	return time.Unix(0, n), n != 0
}

// wait sets how long the next read may take. A descriptor that does not
// support deadlines is read without one, as before.
func (c *Channel) wait(d time.Duration) {
	if c.input == nil {
		return
	}
	deadline := time.Now().Add(d)
	if err := c.input.SetReadDeadline(deadline); err != nil {
		c.input = nil
		return
	}
	// Hurry and Interrupt store their flag before they set the deadline, so
	// a deadline they set just before this one is set again here.
	if limit, ok := c.hurried(); ok && limit.Before(deadline) {
		if err := c.input.SetReadDeadline(limit); err != nil {
			c.input = nil
			return
		}
	}
	if c.isInterrupted() {
		// Interrupt may have set its deadline just before this one.
		if err := c.input.SetReadDeadline(time.Now()); err != nil {
			c.input = nil
		}
	}
}

// ReadVars reads the agi_* environment block Asterisk sends before the first
// command. It fails when stdin ends before the blank line that closes the
// block: without it the next read would take an environment line for a reply.
func (c *Channel) ReadVars() error {
	c.wait(varsTimeout)
	for c.scanner.Scan() {
		line := c.scanner.Text()
		if line == "" {
			return nil
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			c.Vars[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
	}
	c.inputClosed()
	return errors.New("AGI environment ended before its closing blank line")
}

// Cmd sends one command and returns its reply. Once the channel is dead it
// sends nothing and returns the zero Reply.
func (c *Channel) Cmd(cmd string) Reply {
	return c.cmd(cmd, ReplyTimeout)
}

// cmd is Cmd with the time the reply may take. A reply that does not come in
// time leaves the channel dead: a late reply would be read as the answer to
// the next command.
func (c *Channel) cmd(cmd string, timeout time.Duration) Reply {
	if !c.dead && c.isInterrupted() {
		c.markDead("terminated")
	}
	if c.dead {
		return Reply{}
	}
	if strings.ContainsAny(cmd, "\r\n") {
		// A line break would split one command into two and shift every reply
		// after it by one.
		c.logger.Print("ERROR refusing an AGI command that contains a line break")
		return Reply{}
	}
	c.diagnostic.Command = commandCategory(cmd)
	c.diagnostic.Status = 0
	c.diagnostic.Result = 0
	c.diagnostic.ResultKnown = false
	c.logger.Printf("AGI> %s", cmd)
	if err := c.write(cmd + "\n"); err != nil {
		// Nothing reached Asterisk, so no reply is coming: reading now would
		// block on stdin, or take the reply of a later command for this one.
		c.logger.Printf("AGI write failed: %v", err)
		c.markDead("write_error")
		return Reply{}
	}

	c.wait(timeout)
	for c.scanner.Scan() {
		line := c.scanner.Text()

		// FastAGI (and Asterisk with a SIGHUP-less hangup notice) pushes a bare
		// "HANGUP" line. It is not a reply to our command, so skip it and
		// keep reading — but remember the channel is gone.
		if strings.TrimSpace(line) == "HANGUP" {
			c.logger.Println("HANGUP received from Asterisk")
			c.markDead("asterisk_hangup")
			continue
		}

		c.logger.Printf("AGI< %s", line)
		status, continued, ok := replyStatus(line)
		if !ok {
			c.logger.Println("AGI reply without a status code, abandoning the channel")
			c.markDead("protocol_error")
			return Reply{}
		}
		if continued {
			// "520-Invalid command syntax.  Proper usage follows:" opens a
			// usage text that runs until "520 End of proper usage.". Every
			// line of it belongs to this reply.
			last, ok := c.readContinuation(status)
			if !ok {
				return Reply{}
			}
			line = last
		}
		reply := ParseReply(line)
		c.diagnostic.Status = reply.Status
		c.diagnostic.Result, c.diagnostic.ResultKnown = reply.Result, reply.ResultKnown

		switch {
		// 511 is "Command Not Permitted on a dead channel".
		case reply.Status == 511:
			c.markDead("dead_channel")
			c.logger.Println("Channel is dead, stopping AGI commands")
		// RECORD FILE reports a caller who hung up mid-recording as
		// "200 result=-1 (hangup) endpos=N": the recording up to the hangup
		// is on disk, the channel is gone.
		case reply.Status == 200 && reply.Note == "hangup":
			c.markDead("reply_hangup")
			c.logger.Println("Caller hung up during the command")
		}
		return reply
	}
	c.inputClosed()
	return Reply{}
}

// readContinuation consumes a multi-line reply up to its final line, which
// repeats the status followed by a space.
func (c *Channel) readContinuation(status int) (string, bool) {
	prefix := strconv.Itoa(status) + " "
	lines, size := 0, 0
	for c.scanner.Scan() {
		line := c.scanner.Text()
		lines++
		size += len(line)
		if strings.HasPrefix(line, prefix) {
			c.logger.Printf("AGI< %s", line)
			return line, true
		}
		if lines >= maxContinuationLines || size >= maxContinuationBytes {
			c.logger.Println("AGI multi-line reply too long, abandoning the channel")
			c.markDead("protocol_error")
			return "", false
		}
	}
	c.inputClosed()
	return "", false
}

func (c *Channel) write(s string) error {
	n, err := io.WriteString(c.writer, s)
	if err == nil && n < len(s) {
		err = io.ErrShortWrite
	}
	return err
}

// inputClosed classifies the end of stdin.
func (c *Channel) inputClosed() {
	switch err := c.scanner.Err(); {
	case c.isInterrupted():
		c.markDead("terminated")
	case err == nil, errors.Is(err, errTruncatedLine):
		c.markDead("input_eof")
	case errors.Is(err, os.ErrDeadlineExceeded):
		if _, ok := c.hurried(); ok {
			// The caller is gone; the reply Asterisk owed never came.
			c.markDead("signal_hangup")
			return
		}
		c.logger.Println("AGI reply did not come in time, abandoning the channel")
		c.markDead("reply_timeout")
	default:
		c.markDead("input_error")
	}
}

func (c *Channel) markDead(reason string) {
	c.dead = true
	if c.diagnostic.Disconnect == "none" {
		c.diagnostic.Disconnect = reason
	}
}

// Abandon marks the channel dead without talking to Asterisk again: the call
// learned of the hangup from elsewhere (a signal). reason is a fixed category.
func (c *Channel) Abandon(reason string) {
	if !c.dead {
		c.logger.Printf("Channel abandoned: %s", reason)
	}
	c.markDead(reason)
}

func (c *Channel) Diagnostics() Diagnostics { return c.diagnostic }

func commandCategory(cmd string) string {
	switch {
	case cmd == "ANSWER":
		return "answer"
	case cmd == "HANGUP":
		return "hangup"
	case cmd == "CHANNEL STATUS":
		return "status"
	case strings.HasPrefix(cmd, "RECORD FILE "):
		return "record"
	case strings.HasPrefix(cmd, "STREAM FILE "):
		return "playback"
	case strings.HasPrefix(cmd, "EXEC StartMusicOnHold "):
		return "start_moh"
	case cmd == "EXEC StopMusicOnHold":
		return "stop_moh"
	default:
		return "other"
	}
}

// replyStatus reads the three-digit status of a reply line and whether a
// continuation line follows ("520-..." rather than "520 ...").
func replyStatus(line string) (status int, continued, ok bool) {
	if len(line) < 3 {
		return 0, false, false
	}
	status, err := strconv.Atoi(line[:3])
	if err != nil || status < 100 || status > 599 {
		return 0, false, false
	}
	if len(line) == 3 {
		return status, false, true
	}
	switch line[3] {
	case ' ':
		return status, false, true
	case '-':
		return status, true, true
	}
	return 0, false, false
}

var replyNote = regexp.MustCompile(`^\(([a-z]+)\)$`)

// ParseReply reads the status and the whitespace-separated name=value fields
// of a final reply line ("200 result=-1 (hangup) endpos=1234"). Fields are
// matched as whole tokens: a substring search finds "result=" inside other
// text, and status, result and endpos digits collide with one another.
func ParseReply(line string) Reply {
	status, _, ok := replyStatus(line)
	if !ok {
		return Reply{}
	}
	r := Reply{Status: status}
	for _, field := range strings.Fields(line[3:]) {
		switch {
		case strings.HasPrefix(field, "result="):
			if n, err := strconv.Atoi(field[len("result="):]); err == nil && !r.ResultKnown {
				r.Result, r.ResultKnown = n, true
			}
		case strings.HasPrefix(field, "endpos="):
			if n, err := strconv.Atoi(field[len("endpos="):]); err == nil && n >= 0 && !r.EndposKnown {
				r.Endpos, r.EndposKnown = n, true
			}
		default:
			if m := replyNote.FindStringSubmatch(field); m != nil && r.Note == "" {
				r.Note = m[1]
			}
		}
	}
	return r
}

// safePath admits the file names this application generates: AGI arguments
// are split on whitespace and quotes, so a path with either would be read as
// several arguments.
var safePath = regexp.MustCompile(`^[A-Za-z0-9._/+:-]+$`)

// Record records the caller into path+".wav". The recording ends on "#", after
// maxMs, or after silenceSec of silence. Asterisk replies with
// "200 result=0 (timeout) endpos=N" for a recording that ended normally, where
// endpos is its length in samples with the trailing silence cut.
func (c *Channel) Record(path string, maxMs, silenceSec int) Reply {
	if !safePath.MatchString(path) {
		c.logger.Print("ERROR refusing to record into a path AGI cannot quote")
		return Reply{}
	}
	wait := time.Duration(maxMs)*time.Millisecond + mediaTimeout
	return c.cmd(fmt.Sprintf("RECORD FILE %s wav \"#\" %d 0 s=%d", path, maxMs, silenceSec), wait)
}

// PlayAudio streams an audio file to the caller. Asterisk takes the name without
// its extension and picks the format from the files it finds (.wav, .sln).
// "200 result=0" means it played to the end; -1 means it failed or the caller
// hung up, which only the next command can tell apart.
func (c *Channel) PlayAudio(path string) Reply {
	base := strings.TrimSuffix(path, filepath.Ext(path))
	if !safePath.MatchString(base) {
		c.logger.Print("ERROR refusing to play a path AGI cannot quote")
		return Reply{}
	}
	wait := mediaTimeout
	if info, err := os.Stat(path); err == nil {
		wait += time.Duration(info.Size()/bytesPerSec8k+1) * time.Second
	}
	return c.cmd(fmt.Sprintf("STREAM FILE %s \"\"", base), wait)
}

// channelUp is the CHANNEL STATUS result of an answered channel
// (AST_STATE_UP).
const channelUp = 6

// Probe asks Asterisk whether the channel is still up. CHANNEL STATUS is one
// of the commands Asterisk refuses on a hung-up channel (511), so it detects a
// hangup that happened while the application was busy elsewhere: with
// AGISIGHUP=no nothing else tells a local AGI about it. A probe runs only on
// an answered call, so a state other than Up (-1 is "no such channel") means
// the caller is gone as well. A reply without a state proves nothing either
// way and leaves the channel as it was.
func (c *Channel) Probe() bool {
	reply := c.Cmd("CHANNEL STATUS")
	switch {
	case c.dead:
		return false
	case reply.OK() && reply.Result != channelUp:
		c.logger.Printf("Channel no longer up (state %d)", reply.Result)
		c.markDead("channel_down")
		return false
	case !reply.OK():
		c.logger.Printf("WARN CHANNEL STATUS answered without a state (status %d)", reply.Status)
	}
	return true
}

func (c *Channel) IsAlive() bool {
	return !c.dead
}

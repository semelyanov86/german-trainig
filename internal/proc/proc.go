// Package proc runs the helper programs of a call (ffmpeg, piper, the Claude
// and Codex CLIs) under the call's context.
//
// exec.CommandContext alone is not enough here. It kills with SIGKILL, and the
// CLIs run through sudo as another user: SIGKILL cannot be relayed, so sudo
// dies and the CLI it started keeps running — and keeps the output pipe open,
// so reading it to the end would block until the CLI finishes on its own. Run
// therefore asks first with SIGTERM, which sudo relays to the command, kills
// only after a grace period, and stops reading the pipes a grace period after
// the program it started has exited.
package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// GracePeriod is how long a cancelled program gets between SIGTERM and
// SIGKILL, and how long its output pipes may stay open after it exited.
var GracePeriod = 2 * time.Second

// stderrLimit bounds the diagnostic output kept from a program.
const stderrLimit = 64 << 10

// ErrOutputTooLarge reports a program that wrote more than Run accepts.
var ErrOutputTooLarge = errors.New("program output exceeds its limit")

// Result is what a finished program left behind. Stderr is kept for the
// caller's own decision: it may echo the prompt, so it is never logged here.
type Result struct {
	Stdout []byte
	Stderr []byte
}

type output struct {
	data []byte
	err  error
}

// Run starts cmd, feeds it stdin (nil for none; an in-memory reader, since
// Run waits for the copy to end) and collects at most maxOut bytes of stdout
// and 64 KiB of stderr. Once ctx is done the program gets
// SIGTERM, then SIGKILL after GracePeriod, and Run returns ctx's error.
func Run(ctx context.Context, cmd *exec.Cmd, stdin io.Reader, maxOut int) (Result, error) {
	var res Result
	if err := ctx.Err(); err != nil {
		return res, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return res, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		closePipes(outR, outW)
		return res, err
	}
	// The input goes through a pipe Run owns. Handed a plain reader, os/exec
	// would copy it in a goroutine that Wait joins, and a descendant that
	// inherited stdin without reading it (the CLI behind a killed sudo) would
	// hold Wait, and the call, until it exits.
	var inR, inW *os.File
	if stdin != nil {
		if inR, inW, err = os.Pipe(); err != nil {
			closePipes(outR, outW, errR, errW)
			return res, err
		}
		cmd.Stdin = inR
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	startErr := cmd.Start()
	// The program holds its own copies of the pipe ends now; ours would keep
	// the pipes open forever.
	closePipes(outW, errW)
	if inR != nil {
		closePipes(inR)
	}
	if startErr != nil {
		closePipes(outR, errR)
		if inW != nil {
			closePipes(inW)
		}
		return res, startErr
	}
	fed := make(chan error, 1)
	if inW != nil {
		go feed(inW, stdin, fed)
	}
	stdout := drain(outR, maxOut)
	stderr := drain(errR, stderrLimit)

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	var waitErr error
	select {
	case waitErr = <-exited:
	case <-ctx.Done():
		waitErr = stop(cmd.Process, exited)
	}
	// Input the program left unread is dropped with it: closing the writer
	// releases a feed blocked on a full pipe, so the wait for it is short.
	var inputErr error
	if inW != nil {
		closePipes(inW)
		inputErr = <-fed
	}

	// Normally both pipes reach EOF together with the program. A grandchild
	// that outlived it (the CLI behind a killed sudo) may hold them open: its
	// output is not waited for beyond the grace period.
	var out, diag output
	deadline := time.After(GracePeriod)
	for stdout != nil || stderr != nil {
		select {
		case out = <-stdout:
			stdout = nil
		case diag = <-stderr:
			stderr = nil
		case <-deadline:
			closePipes(outR, errR)
			deadline = nil
		}
	}
	closePipes(outR, errR)

	res.Stdout, res.Stderr = out.data, diag.data
	if len(res.Stderr) > stderrLimit {
		res.Stderr = res.Stderr[:stderrLimit]
	}
	switch {
	case ctx.Err() != nil:
		return res, ctx.Err()
	case len(out.data) > maxOut:
		res.Stdout = out.data[:maxOut]
		return res, ErrOutputTooLarge
	case waitErr != nil:
		return res, waitErr
	case out.err != nil:
		return res, out.err
	}
	// Only a failure of the input itself counts; a program that stopped
	// reading has already said what it thinks through its exit status.
	if inputErr != nil && !errors.Is(inputErr, syscall.EPIPE) && !errors.Is(inputErr, os.ErrClosed) {
		return res, fmt.Errorf("program input: %w", inputErr)
	}
	return res, nil
}

// feed writes the program's input and closes the pipe after it, so the
// program sees the end of its input.
func feed(w *os.File, r io.Reader, fed chan<- error) {
	_, err := io.Copy(w, r)
	closePipes(w)
	fed <- err
}

// drain reads at most limit+1 bytes of a pipe, then discards the rest so the
// writer is never blocked on a full pipe.
func drain(r *os.File, limit int) <-chan output {
	done := make(chan output, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
		if err == nil && len(data) > limit {
			_, err = io.Copy(io.Discard, r)
		}
		if errors.Is(err, os.ErrClosed) {
			err = errors.New("program output still open after it exited")
		}
		done <- output{data, err}
	}()
	return done
}

// stop asks the program to end with SIGTERM, which sudo relays, and kills it
// after GracePeriod. A SIGTERM that cannot be delivered goes straight to the
// kill; a kill that fails for any reason but the program having exited
// already is reported instead of waited on, so a call is never held by a
// program it cannot stop.
func stop(p *os.Process, exited <-chan error) error {
	if p.Signal(syscall.SIGTERM) == nil {
		select {
		case err := <-exited:
			return err
		case <-time.After(GracePeriod):
		}
	}
	if err := p.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("stop program: %w", err)
	}
	return <-exited
}

// closePipes releases pipe ends. Close on a pipe frees the descriptor whatever
// it returns, and no data rides on it: the reader has its bytes or has been
// told to stop.
func closePipes(files ...*os.File) {
	for _, f := range files {
		_ = f.Close() //nolint:errcheck // see above: the descriptor is released either way
	}
}

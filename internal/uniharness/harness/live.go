// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package harness

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Process is a harness CLI that is kept running between inputs, so that
// follow-up inputs skip the CLI's startup and session loading. A Process
// handles one input at a time.
type Process interface {
	// Send hands one input to the process and blocks until the agent is
	// done with it. If ctx ends first, the process is stopped (and must be
	// replaced by a new one for further inputs).
	Send(ctx context.Context, req Request, emit func(Event)) (Result, error)
	// Compact asks the agent to compact the session's conversation. It
	// blocks and handles ctx like Send; req.Prompt is ignored.
	Compact(ctx context.Context, req Request, emit func(Event)) (Result, error)
	// Exited is closed once the process has exited and been reaped.
	Exited() <-chan struct{}
	// Close stops the process: stdin is closed so the CLI can exit on its
	// own, and the process group is killed if it has not exited after
	// waitDelay. Close blocks until the process has been reaped.
	Close()
}

// Live is implemented by harnesses whose CLI can handle several inputs in
// a single process.
type Live interface {
	Harness
	// Start launches a process for the session described by req (workdir,
	// model, permission mode, MCP servers, env and NativeSessionID to
	// resume). req.Prompt is ignored; inputs are given to Process.Send.
	Start(req Request) (Process, error)
}

// runOnce handles a single input with a fresh process. It implements
// Harness.Run for Live harnesses.
func runOnce(ctx context.Context, l Live, req Request, emit func(Event)) (Result, error) {
	p, err := l.Start(req)
	if err != nil {
		return Result{}, err
	}
	defer p.Close()
	return p.Send(ctx, req, emit)
}

// compactOnce compacts a conversation with a fresh process. It implements
// Harness.Compact for Live harnesses.
func compactOnce(ctx context.Context, l Live, req Request, emit func(Event)) (Result, error) {
	p, err := l.Start(req)
	if err != nil {
		return Result{}, err
	}
	defer p.Close()
	return p.Compact(ctx, req, emit)
}

// turnParser drives a long-running harness process, one input (turn) at a
// time. All methods are called with the process lock held, never
// concurrently.
type turnParser interface {
	// attach is called once, right after the process started. It may
	// write to the process (e.g. a protocol handshake).
	attach(in *stdinWriter)
	// begin starts a new input. It returns the bytes to write to the
	// process' stdin, or nil if the parser sends the input itself later
	// (e.g. once a handshake completes). ctx ends when the input does.
	begin(ctx context.Context, req Request) ([]byte, error)
	// parseLine converts an output line into events. Lines arriving
	// between inputs are parsed too; their events are dropped.
	parseLine(line []byte) []Event
	// done reports whether the current input has finished.
	done() bool
	// result returns the outcome of the current (or last) input.
	result() Result
	// broken reports that the process cannot take further inputs.
	broken() bool
}

// liveProcess runs a harness CLI with a turnParser.
type liveProcess struct {
	bin    string
	cmd    *exec.Cmd
	in     *stdinWriter
	stderr *tailBuffer

	mu       sync.Mutex
	p        turnParser
	emit     func(Event)   // nil between inputs
	turnDone chan struct{} // closed when the current input finishes
	busy     bool

	exited  chan struct{} // closed after the process was reaped and its output read
	waitErr error         // set before exited is closed
	scanErr error         // set before exited is closed

	closeOnce sync.Once
}

// startProcess launches c and attaches p. c.stdin and c.interactive are
// ignored: stdin always stays open for inputs.
func startProcess(c command, p turnParser) (*liveProcess, error) {
	cmd := exec.Command(c.bin, c.args...)
	cmd.Dir = c.dir
	cmd.Env = environ(os.Environ(), c.env)
	setProcessGroup(cmd)
	cmd.WaitDelay = waitDelay
	w, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// As in runCommand, stdout goes through an io.Pipe so Wait never hangs
	// on a leftover child holding the OS pipe open.
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	lp := &liveProcess{
		bin: c.bin, cmd: cmd, in: &stdinWriter{w: w}, stderr: &tailBuffer{max: stderrTailBytes},
		p: p, exited: make(chan struct{}),
	}
	cmd.Stderr = lp.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", c.bin, err)
	}
	waited := make(chan struct{})
	go func() {
		lp.waitErr = cmd.Wait()
		killProcessGroup(cmd) // leftovers of the harness
		lp.in.close()
		pw.Close()
		close(waited)
	}()
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 || line[0] != '{' {
				continue // ignore non-JSON noise (banners, warnings)
			}
			lp.handle(line)
		}
		if err := sc.Err(); err != nil {
			lp.scanErr = err
			killProcessGroup(cmd) // its output can no longer be parsed
			_, _ = io.Copy(io.Discard, pr)
		}
		<-waited
		close(lp.exited)
	}()
	lp.mu.Lock()
	p.attach(lp.in)
	lp.mu.Unlock()
	return lp, nil
}

// handle parses one output line and, during an input, forwards its events.
// Only the output goroutine calls it, so events are emitted in order.
func (lp *liveProcess) handle(line []byte) {
	lp.mu.Lock()
	evs := lp.p.parseLine(line)
	emit := lp.emit
	finished := lp.busy && lp.p.done()
	lp.mu.Unlock()
	if emit != nil {
		for _, ev := range evs {
			emit(ev)
		}
	}
	if finished {
		lp.endTurn()
	}
}

func (lp *liveProcess) endTurn() {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	if lp.busy {
		lp.busy, lp.emit = false, nil
		close(lp.turnDone)
	}
}

func (lp *liveProcess) Exited() <-chan struct{} { return lp.exited }

// Compact runs a compaction as a turn of the process: the parser sends the
// agent's compact command instead of an input.
func (lp *liveProcess) Compact(ctx context.Context, req Request, emit func(Event)) (Result, error) {
	req.compact = true
	return lp.Send(ctx, req, emit)
}

func (lp *liveProcess) Send(ctx context.Context, req Request, emit func(Event)) (Result, error) {
	select {
	case <-lp.exited:
		return Result{}, lp.exitError()
	default:
	}
	lp.mu.Lock()
	if lp.busy {
		lp.mu.Unlock()
		return Result{}, errors.New("agent process is busy with another input")
	}
	msg, err := lp.p.begin(ctx, req)
	if err != nil {
		lp.mu.Unlock()
		return Result{}, err
	}
	done := make(chan struct{})
	lp.busy, lp.emit, lp.turnDone = true, emit, done
	already := lp.p.done() // e.g. the handshake had already failed
	lp.mu.Unlock()
	if already {
		lp.endTurn()
	} else if msg != nil {
		if err := lp.in.writeRaw(msg); err != nil {
			lp.abort()
			return lp.finish(fmt.Errorf("writing to %s: %w", lp.bin, err))
		}
	}

	select {
	case <-done:
	case <-lp.exited:
	case <-ctx.Done():
	}
	select {
	case <-done: // finished, even if the process exited or ctx ended just after
		return lp.finish(nil)
	default:
	}
	if ctx.Err() != nil {
		lp.abort()
		return lp.finish(ctx.Err())
	}
	// The process exited in the middle of the input.
	lp.endTurn()
	return lp.finish(lp.exitError())
}

// finish returns the input's result. A process that can take no further
// inputs is stopped.
func (lp *liveProcess) finish(err error) (Result, error) {
	lp.mu.Lock()
	res, broken := lp.p.result(), lp.p.broken()
	lp.mu.Unlock()
	if broken {
		lp.Close()
	}
	return res, err
}

// exitError describes why the process exited. A clean exit is not an error.
func (lp *liveProcess) exitError() error {
	<-lp.exited
	if lp.scanErr != nil {
		return fmt.Errorf("reading agent output: %w", lp.scanErr)
	}
	err := lp.waitErr
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		// The CLI's own stderr is the most useful diagnostic (e.g. "not
		// logged in"). The API is only reachable by the authenticated
		// operator of this machine, so surfacing a bounded tail is OK.
		return fmt.Errorf("%s exited with code %d: %s", lp.bin, ee.ExitCode(), strings.TrimSpace(lp.stderr.String()))
	}
	return err
}

// abort interrupts the harness (SIGINT to its process group), kills the
// group if it is still running after waitDelay, and waits until it has been
// reaped.
func (lp *liveProcess) abort() {
	_ = interruptProcess(lp.cmd)
	lp.waitOrKill()
	lp.endTurn()
}

func (lp *liveProcess) Close() {
	lp.closeOnce.Do(func() {
		lp.in.close() // the CLIs exit when stdin closes
		lp.waitOrKill()
	})
	<-lp.exited
}

func (lp *liveProcess) waitOrKill() {
	t := time.NewTimer(waitDelay)
	defer t.Stop()
	select {
	case <-lp.exited:
	case <-t.C:
		killProcessGroup(lp.cmd)
		<-lp.exited
	}
}

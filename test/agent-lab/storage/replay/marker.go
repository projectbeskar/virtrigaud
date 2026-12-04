//go:build virtrigaud_dev && linux

/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package replay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Marker writes one mark to every device log of the recording. When Mark
// returns nil the mark is in every log; until then the caller (the workload,
// or the agent paused at a journal crash point) waits.
type Marker interface {
	Mark(ctx context.Context, text string) error
}

// Admin runs the pool registration, which the agent serves to root only
// over its admin socket.
type Admin interface {
	Register(ctx context.Context, socket, name, path string, agentUID uint32) error
}

// Helper protocol: one request line, one reply line.
const (
	helperMark     = "MARK"
	helperRegister = "REGISTER"
	helperOK       = "OK"
	helperErr      = "ERR"
)

// ErrHelperBroken is returned by every call after one failed or was cut
// short by its context: the request and reply lines may be out of step.
var ErrHelperBroken = errors.New("the helper pipes are out of step after an earlier failure")

// pipe is one request pipe and one reply pipe of the root helper. Calls on
// one pipe are serialised; each honours its context: when the context ends
// the call returns at once (the pipes' deadline is moved to the past) and the
// pipe is broken for good.
type pipe struct {
	mu     sync.Mutex
	req    *os.File
	rf     *os.File
	rep    *bufio.Reader
	broken bool
}

// openPipe opens request for writing, then reply for reading; both opens
// wait for the helper, which opens them in the same order.
func openPipe(request, reply string) (*pipe, error) {
	req, err := os.OpenFile(request, os.O_WRONLY, 0) // #nosec G304 -- a guest pipe named on the command line
	if err != nil {
		return nil, fmt.Errorf("open the helper's request pipe: %w", err)
	}
	rf, err := os.Open(reply) // #nosec G304 -- a guest pipe named on the command line
	if err != nil {
		_ = req.Close()
		return nil, fmt.Errorf("open the helper's reply pipe: %w", err)
	}
	return &pipe{req: req, rf: rf, rep: bufio.NewReader(rf)}, nil
}

// call sends one request line and reads the reply.
func (p *pipe) call(ctx context.Context, line string) error {
	if strings.ContainsAny(line, "\n\r") {
		return errors.New("helper request with a line break")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken {
		return ErrHelperBroken
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = p.req.SetDeadline(time.Unix(1, 0))
		_ = p.rf.SetDeadline(time.Unix(1, 0))
	})
	defer stop()
	fail := func(what string, err error) error {
		p.broken = true
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("helper %s: %w", what, cerr)
		}
		return fmt.Errorf("helper %s: %w", what, err)
	}
	if _, err := p.req.WriteString(line + "\n"); err != nil {
		return fail("request", err)
	}
	reply, err := p.rep.ReadString('\n')
	if err != nil {
		return fail("reply", err)
	}
	reply = strings.TrimRight(reply, "\n")
	if reply == helperOK {
		return nil
	}
	return fmt.Errorf("helper: %s", strings.TrimPrefix(reply, helperErr+" "))
}

func (p *pipe) close() error { return errors.Join(p.req.Close(), p.rf.Close()) }

// PipeMarker is a Marker that asks the root helper of the guest scripts, on
// its own pair of named pipes, to write each mark ("MARK <text>") to the
// dm-log-writes devices; it waits for "OK".
type PipeMarker struct{ p *pipe }

// OpenPipeMarker opens the helper's mark pipes.
func OpenPipeMarker(request, reply string) (*PipeMarker, error) {
	p, err := openPipe(request, reply)
	if err != nil {
		return nil, err
	}
	return &PipeMarker{p: p}, nil
}

// Mark implements Marker. A mark is one word: dm-log-writes takes it as one
// message argument.
func (m *PipeMarker) Mark(ctx context.Context, text string) error {
	if text == "" || strings.ContainsAny(text, " \t") {
		return fmt.Errorf("helper mark %q is empty or has white space", text)
	}
	return m.p.call(ctx, helperMark+" "+text)
}

// Close closes the pipes; the helper sees the end of its requests.
func (m *PipeMarker) Close() error { return m.p.close() }

// PipeAdmin is an Admin that asks the root helper, on a pair of named pipes
// of its own ("REGISTER <socket> <name> <path> <uid>"), to register the
// pool. It has its own pipes because the registration commits to the
// agent's journal, whose commit marks must keep flowing on the mark pipes
// while the registration waits.
type PipeAdmin struct{ p *pipe }

// OpenPipeAdmin opens the helper's admin pipes.
func OpenPipeAdmin(request, reply string) (*PipeAdmin, error) {
	p, err := openPipe(request, reply)
	if err != nil {
		return nil, err
	}
	return &PipeAdmin{p: p}, nil
}

// Register implements Admin.
func (a *PipeAdmin) Register(ctx context.Context, socket, name, path string, agentUID uint32) error {
	for _, f := range []string{socket, name, path} {
		if f == "" || strings.ContainsAny(f, " \t") {
			return fmt.Errorf("helper registration: field %q is empty or has a space", f)
		}
	}
	return a.p.call(ctx, strings.Join([]string{helperRegister, socket, name, path, strconv.FormatUint(uint64(agentUID), 10)}, " "))
}

// Close closes the pipes.
func (a *PipeAdmin) Close() error { return a.p.close() }

// Recorder is a Marker that only records the marks (tests, and dry runs
// without devices).
type Recorder struct {
	mu    sync.Mutex
	marks []string
}

// Mark implements Marker.
func (r *Recorder) Mark(_ context.Context, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.marks = append(r.marks, text)
	return nil
}

// Marks returns the recorded marks.
func (r *Recorder) Marks() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.marks...)
}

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

// PipeHelper talks to the root helper of the guest scripts over two named
// pipes: it writes "MARK <text>" or "REGISTER <socket> <name> <path> <uid>"
// to the request pipe and reads "OK" or "ERR <message>" from the reply pipe.
// The helper writes the mark to both dm-log-writes devices (dmsetup message)
// or runs the registration before it replies. It is both a Marker and an
// Admin. Calls are serialised.
type PipeHelper struct {
	mu  sync.Mutex
	req *os.File
	rep *bufio.Reader
	rf  *os.File
}

// OpenPipeHelper opens the request pipe for writing, then the reply pipe for
// reading; both opens wait for the helper (which opens them in the same
// order).
func OpenPipeHelper(request, reply string) (*PipeHelper, error) {
	req, err := os.OpenFile(request, os.O_WRONLY, 0) // #nosec G304 -- a guest pipe named on the command line
	if err != nil {
		return nil, fmt.Errorf("open the helper's request pipe: %w", err)
	}
	rf, err := os.Open(reply) // #nosec G304 -- a guest pipe named on the command line
	if err != nil {
		_ = req.Close()
		return nil, fmt.Errorf("open the helper's reply pipe: %w", err)
	}
	return &PipeHelper{req: req, rep: bufio.NewReader(rf), rf: rf}, nil
}

// call sends one request line and reads the reply.
func (h *PipeHelper) call(line string) error {
	if strings.ContainsAny(line, "\n\r") {
		return errors.New("helper request with a line break")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, err := h.req.WriteString(line + "\n"); err != nil {
		return fmt.Errorf("helper request: %w", err)
	}
	reply, err := h.rep.ReadString('\n')
	if err != nil {
		return fmt.Errorf("helper reply: %w", err)
	}
	reply = strings.TrimRight(reply, "\n")
	if reply == helperOK {
		return nil
	}
	return fmt.Errorf("helper: %s", strings.TrimPrefix(reply, helperErr+" "))
}

// Mark implements Marker. A mark is one word: dm-log-writes takes it as one
// message argument.
func (h *PipeHelper) Mark(_ context.Context, text string) error {
	if text == "" || strings.ContainsAny(text, " \t") {
		return fmt.Errorf("helper mark %q is empty or has white space", text)
	}
	return h.call(helperMark + " " + text)
}

// Register implements Admin.
func (h *PipeHelper) Register(_ context.Context, socket, name, path string, agentUID uint32) error {
	for _, f := range []string{socket, name, path} {
		if f == "" || strings.ContainsAny(f, " \t") {
			return fmt.Errorf("helper registration: field %q is empty or has a space", f)
		}
	}
	return h.call(strings.Join([]string{helperRegister, socket, name, path, strconv.FormatUint(uint64(agentUID), 10)}, " "))
}

// Close closes both pipes; the helper sees the end of its requests.
func (h *PipeHelper) Close() error {
	return errors.Join(h.req.Close(), h.rf.Close())
}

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

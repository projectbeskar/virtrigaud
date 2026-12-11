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

package opstore_test

import (
	"bytes"
	"sync"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
)

// TestExecute_StepTrace: every step the executor runs is traced at its
// start and at its end, in plan order, with the operation, the VM and
// whether the executor failed.
func TestExecute_StepTrace(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	var got []opstore.StepEvent
	h.opts = func(o *opstore.Options) {
		o.StepTrace = func(ev opstore.StepEvent) {
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
		}
	}
	h.fresh()
	r := h.req("vm", rid(), kCreate, 1)
	h.mustAccept(r)
	h.exec.fail["start"] = errDefinite
	if v := h.run(r); v.State != opstore.StateFailedDirty {
		t.Fatalf("state %v", v.State)
	}
	want := []struct {
		step   string
		end    bool
		failed bool
	}{{"prepare", false, false}, {"prepare", true, false}, {"start", false, false}, {"start", true, true}}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("traced %+v", got)
	}
	for i, w := range want {
		ev := got[i]
		if ev.Step != w.step || ev.End != w.end || ev.Failed != w.failed || ev.Index != i/2 || ev.VMUID != "vm" ||
			ev.Kind != kCreate || !bytes.Equal(ev.Ref.OpID, r.OpID) || !bytes.Equal(ev.Ref.EnrolmentID, r.EnrolmentID) {
			t.Errorf("event %d: %+v, want %+v", i, ev, w)
		}
	}
}

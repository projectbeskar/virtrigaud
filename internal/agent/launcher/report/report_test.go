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

package report

import (
	"encoding/binary"
	"errors"
	"testing"
)

func record(kind Kind, step uint32, errno int32) []byte {
	b := make([]byte, Size)
	binary.LittleEndian.PutUint32(b[0:], Magic)
	binary.LittleEndian.PutUint16(b[4:], Format)
	binary.LittleEndian.PutUint16(b[6:], uint16(kind))
	binary.LittleEndian.PutUint32(b[8:], step)
	binary.LittleEndian.PutUint32(b[12:], uint32(errno))
	binary.LittleEndian.PutUint32(b[56:], 4)
	return b
}

func TestExecAttempted(t *testing.T) {
	ready := record(KindReady, StepReport, 0)
	recs, err := Decode(ready)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := ExecAttempted(recs); err != nil || r.LandlockABI != 4 {
		t.Fatalf("ready alone: %v %+v", err, r)
	}
	recs, _ = Decode(append(append([]byte{}, ready...), record(KindError, StepExec, 8)...))
	var se *StepError
	if _, err := ExecAttempted(recs); !errors.As(err, &se) || se.Step != StepExec || se.Errno != 8 {
		t.Fatalf("ready then exec error: %v", err)
	}
	recs, _ = Decode(record(KindError, 3, 74))
	if _, err := ExecAttempted(recs); !errors.As(err, &se) || se.Step != 3 {
		t.Fatalf("step 3 error: %v", err)
	}
	if _, err := ExecAttempted(nil); err == nil {
		t.Fatal("no record is a success")
	}
	recs, _ = Decode(append(append([]byte{}, ready...), ready...))
	if _, err := ExecAttempted(recs); err == nil {
		t.Fatal("two ready records are a success")
	}
}

func TestDecodeRefusesMalformed(t *testing.T) {
	if _, err := Decode(make([]byte, Size-1)); err == nil {
		t.Fatal("a partial record decoded")
	}
	if _, err := Decode(make([]byte, Size)); err == nil {
		t.Fatal("a zero record decoded")
	}
	b := record(KindReady, StepReport, 0)
	binary.LittleEndian.PutUint16(b[6:], 9)
	if _, err := Decode(b); err == nil {
		t.Fatal("an unknown kind decoded")
	}
}

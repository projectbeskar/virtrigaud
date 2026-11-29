//go:build virtrigaud_dev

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

package ready

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func seedInputs(f testing.TB) [][]byte {
	var out [][]byte
	add := func(b []byte) { out = append(out, b) }
	r := sampleReady()
	good, err := Encode(r)
	require.NoError(f, err)
	v3, err := encode(r, 3)
	require.NoError(f, err)
	add(good)
	add(v3)
	add(good[:len(good)/2])
	add(append(append([]byte(nil), good...), '\n'))
	add(bytes.Replace(good, []byte(`"gen":"3"`), []byte(`"gen":"03"`), 1))
	add(bytes.Replace(good, []byte(`"v":2,`), []byte(`"v":2,"v":2,`), 1))
	add(sealUnchecked(f, r, 2, 1, 0))
	add([]byte(`{"v":2}`))
	add([]byte(`{"v":99,"files":[]}`))
	add([]byte(`[]`))
	add([]byte{})
	return out
}

func fuzzSeeds(f *testing.F) {
	for _, b := range seedInputs(f) {
		f.Add(b)
	}
}

// FuzzDecode: Decode never panics, and whatever it accepts is exactly what
// Encode writes for it (so a record has one spelling).
func FuzzDecode(f *testing.F) {
	fuzzSeeds(f)
	f.Fuzz(func(t *testing.T, in []byte) {
		r, err := Decode(in)
		if err != nil {
			return
		}
		out, err := Encode(r)
		if err != nil {
			t.Fatalf("a decoded record does not encode: %v", err)
		}
		if !bytes.Equal(in, out) {
			t.Fatalf("decoded record has a second spelling:\n in: %q\nout: %q", in, out)
		}
		again, err := Decode(out)
		if err != nil || again.Gen != r.Gen || len(again.Files) != len(r.Files) {
			t.Fatalf("round trip: %v", err)
		}
	})
}

// FuzzVerify: Verify never panics on any record and any observations, and a
// record that does not decode is never verified.
func FuzzVerify(f *testing.F) {
	fuzzSeeds(f)
	f.Fuzz(func(t *testing.T, in []byte) {
		r := sampleReady()
		v := Verify(in, sampleExpect(), sampleObserved(r))
		if _, err := Decode(in); err != nil && v.Verified {
			t.Fatal("an undecodable record verified")
		}
		if !v.Verified && v.Reason == "" {
			t.Fatal("a hold without a reason")
		}
	})
}

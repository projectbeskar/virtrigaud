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

package fencing

import (
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// JSON Patch (RFC 6902) operation names used here.
const (
	opTest    = "test"
	opAdd     = "add"
	opReplace = "replace"
)

// patchOp is one JSON Patch operation. Value is the JSON encoding of the
// operation's value.
type patchOp struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value,omitempty"`
}

// jsonPatch builds a JSON Patch document.
type jsonPatch struct {
	ops []patchOp
	err error
}

// str appends an operation whose value is the JSON string s.
func (p *jsonPatch) str(op, path, s string) {
	raw, err := json.Marshal(s)
	if err != nil {
		p.err = fmt.Errorf("encode JSON Patch value for %s: %w", path, err)
		return
	}
	p.ops = append(p.ops, patchOp{Op: op, Path: path, Value: raw})
}

// num appends an operation whose value is the JSON number n.
func (p *jsonPatch) num(op, path string, n int64) {
	p.ops = append(p.ops, patchOp{Op: op, Path: path, Value: json.RawMessage(fmt.Sprintf("%d", n))})
}

// strMap appends an operation whose value is the JSON object m.
func (p *jsonPatch) strMap(op, path string, m map[string]string) {
	raw, err := json.Marshal(m)
	if err != nil {
		p.err = fmt.Errorf("encode JSON Patch value for %s: %w", path, err)
		return
	}
	p.ops = append(p.ops, patchOp{Op: op, Path: path, Value: raw})
}

// testStr appends a test of path against the string s.
func (p *jsonPatch) testStr(path, s string) { p.str(opTest, path, s) }

// bytes returns the encoded patch.
func (p *jsonPatch) bytes() ([]byte, error) {
	if p.err != nil {
		return nil, p.err
	}
	return json.Marshal(p.ops)
}

// isTestFailure reports whether err is the API server refusing a JSON Patch
// because one of its operations did not apply: a failed "test", a "replace"
// of a missing key (422 Unprocessable Entity), or a conflict. The caller
// re-reads.
func isTestFailure(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsConflict(err) || apierrors.IsBadRequest(err)
}

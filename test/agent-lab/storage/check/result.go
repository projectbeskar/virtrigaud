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

package check

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
)

// StateRef names the device state a case replays.
type StateRef struct {
	// Device is the device's name.
	Device string `json:"device"`
	// ID is the state's number on the device.
	ID int `json:"id"`
	// Kind is the state's kind.
	Kind string `json:"kind"`
	// At is the state's crash point.
	At int `json:"at"`
	// Seed is the state's seed, when it was drawn at random.
	Seed uint64 `json:"seed,omitempty"`
}

// Result is one line of a replay's results (JSON lines): one crash state,
// what was observed and the verdict.
type Result struct {
	// Case numbers the case in the plan.
	Case int `json:"case"`
	// Topology is "two-device" or "single-device".
	Topology string `json:"topology"`
	// FS is the filesystem of the run (xfs, ext4).
	FS string `json:"fs,omitempty"`
	// States are the device states of the case.
	States []StateRef `json:"states"`
	// Pair is how a two-device pair was chosen.
	Pair string `json:"pair,omitempty"`
	// CrashMark is the case's crash mark.
	CrashMark int `json:"crashMark"`
	// Corruption is the journal corruption shape applied ("" none).
	Corruption string `json:"corruption,omitempty"`
	// Mount is set when a filesystem of the state did not mount (the guest
	// records it; the agent did not run).
	Mount string `json:"mount,omitempty"`
	// Classification is the verdict.
	Classification
	// Observation is what the run showed.
	Observation *Observation `json:"observation,omitempty"`
}

// WriteResult writes r as one JSON line.
func WriteResult(w io.Writer, r *Result) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("check: encode a result: %w", err)
	}
	if _, err := w.Write(append(raw, '\n')); err != nil {
		return fmt.Errorf("check: write a result: %w", err)
	}
	return nil
}

// Summary counts a replay's results.
type Summary struct {
	// Total is the number of results.
	Total int `json:"total"`
	// Verdicts counts the results by verdict.
	Verdicts map[string]int `json:"verdicts"`
	// ByKind counts the verdicts by the kinds of the case's states
	// ("prefix", "none+drop", ...).
	ByKind map[string]map[string]int `json:"byKind"`
	// Corrupted counts the verdicts of the corrupted cases by shape.
	Corrupted map[string]map[string]int `json:"corrupted,omitempty"`
	// Applied counts, by shape, the corrupted cases whose corruption was
	// applied and judged (not NOT_APPLICABLE, not ERROR).
	Applied map[string]int `json:"applied,omitempty"`
	// Failures are the cases that did not pass, with their first reason.
	Failures []string `json:"failures,omitempty"`
}

// Pass reports a replay with at least one judged case and no FAIL,
// SILENT_WRONG or ERROR. NOT_APPLICABLE cases are counted apart.
func (s *Summary) Pass() bool {
	return s.Verdicts[VerdictPass] > 0 && s.Verdicts[VerdictFail] == 0 && s.Verdicts[VerdictSilentWrong] == 0 && s.Verdicts[VerdictError] == 0
}

// ShortShapes returns the shapes of shapes with fewer than min applied
// corruptions.
func (s *Summary) ShortShapes(shapes []string, min int) []string {
	var out []string
	for _, sh := range shapes {
		if s.Applied[sh] < min {
			out = append(out, sh)
		}
	}
	return out
}

// Detected reports a replay that found a FAIL or a SILENT_WRONG.
func (s *Summary) Detected() bool {
	return s.Verdicts[VerdictFail] > 0 || s.Verdicts[VerdictSilentWrong] > 0
}

// maxListedFailures bounds Summary.Failures.
const maxListedFailures = 50

// Summarize reads the result lines of r and counts them.
func Summarize(r io.Reader) (*Summary, error) {
	s := &Summary{Verdicts: map[string]int{}, ByKind: map[string]map[string]int{}, Corrupted: map[string]map[string]int{},
		Applied: map[string]int{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var res Result
		if err := json.Unmarshal(sc.Bytes(), &res); err != nil {
			return nil, fmt.Errorf("check: result line %d: %w", s.Total+1, err)
		}
		s.Total++
		s.Verdicts[res.Verdict]++
		kinds := make([]string, 0, len(res.States))
		for _, st := range res.States {
			kinds = append(kinds, st.Kind)
		}
		sort.Strings(kinds)
		key := fmt.Sprint(kinds)
		if s.ByKind[key] == nil {
			s.ByKind[key] = map[string]int{}
		}
		s.ByKind[key][res.Verdict]++
		if res.Corruption != "" {
			if s.Corrupted[res.Corruption] == nil {
				s.Corrupted[res.Corruption] = map[string]int{}
			}
			s.Corrupted[res.Corruption][res.Verdict]++
			if res.Verdict != VerdictNotApplicable && res.Verdict != VerdictError {
				s.Applied[res.Corruption]++
			}
		}
		if res.Verdict != VerdictPass && res.Verdict != VerdictNotApplicable && len(s.Failures) < maxListedFailures {
			why := ""
			if len(res.Failures) > 0 {
				why = res.Failures[0]
			}
			s.Failures = append(s.Failures, fmt.Sprintf("case %d %v: %s %s", res.Case, kinds, res.Verdict, why))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("check: read the results: %w", err)
	}
	return s, nil
}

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

package label

import "testing"

// TestPairForDistinctInRange: every index below Pairs gets a distinct pair
// inside the range with C1 < C2; the index past the last is refused.
func TestPairForDistinctInRange(t *testing.T) {
	m := Map{CatMin: 10, CatMax: 14}
	if m.Pairs() != 10 {
		t.Fatalf("pairs %d", m.Pairs())
	}
	seen := map[Key]bool{}
	for i := uint64(0); i < m.Pairs(); i++ {
		k, ok := m.PairFor(i)
		if !ok || k.C1 >= k.C2 || k.C1 < m.CatMin || k.C2 > m.CatMax || seen[k] {
			t.Fatalf("index %d: %+v %v", i, k, ok)
		}
		seen[k] = true
	}
	if k, ok := m.PairFor(0); k.C1 != 10 || k.C2 != 11 || !ok {
		t.Errorf("first pair %+v", k)
	}
	if k, ok := m.PairFor(9); k.C1 != 13 || k.C2 != 14 || !ok {
		t.Errorf("last pair %+v", k)
	}
	if _, ok := m.PairFor(10); ok {
		t.Error("an index past the last pair got one")
	}
	if (Map{CatMin: 3, CatMax: 3}).Pairs() != 0 {
		t.Error("a one-category range has a pair")
	}
	full := Map{CatMin: 0, CatMax: MaxCategory}
	if k, ok := full.PairFor(full.Pairs() - 1); !ok || k.C1 != MaxCategory-1 || k.C2 != MaxCategory {
		t.Errorf("last pair of the full range %+v %v", k, ok)
	}
}

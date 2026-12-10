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

package daemon

import (
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
)

// TestStaleSaveWatchLogsOnceEachWay: the count of stale clock floor saves is
// logged once (through slog's Warn, as the daemon does elsewhere) when it reaches the threshold, nothing more while
// it stays up or climbs, and once when it clears.
func TestStaleSaveWatchLogsOnceEachWay(t *testing.T) {
	var lines []string
	log := funcr.New(func(prefix, args string) { lines = append(lines, prefix+args) }, funcr.Options{Verbosity: 1})
	var w staleSaveWatch

	counts := []int{0, 1, 2}
	for _, c := range counts {
		w.observe(log, c)
	}
	assert.Empty(t, lines, "below the threshold: silent")

	for _, c := range []int{staleSaveWarnThreshold, staleSaveWarnThreshold + 1, staleSaveWarnThreshold + 9} {
		w.observe(log, c)
	}
	if assert.Len(t, lines, 1, "one warning however high the count climbs") {
		assert.Contains(t, lines[0], "keep being refused as stale")
	}

	w.observe(log, 1) // lower but not clear
	assert.Len(t, lines, 1)
	w.observe(log, 0)
	w.observe(log, 0)
	if assert.Len(t, lines, 2, "one message at the clear") {
		assert.True(t, strings.Contains(lines[1], "go through again"))
	}

	w.observe(log, staleSaveWarnThreshold)
	assert.Len(t, lines, 3, "a new run warns again")
}

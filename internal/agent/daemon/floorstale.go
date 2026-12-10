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
	"log/slog"

	"github.com/go-logr/logr"
)

// staleSaveWarnThreshold is how many periodic clock floor saves in a row the
// store may refuse as stale (taken before a committed catch-up) before the
// daemon says so. One or two are the ordinary race with a catch-up; a count
// that stays up means the stored record is not following the floor.
const staleSaveWarnThreshold = 3

// staleSaveWatch logs, once, that the clock floor's saves keep being refused
// as stale, and once when they go through again. The zero value is ready; it
// is used from the daemon's one periodic loop.
type staleSaveWatch struct {
	warned bool
}

// observe is called with the floor's count of consecutive stale save
// refusals after each periodic observation: it logs at warn level when the
// count reaches staleSaveWarnThreshold (once, however high it climbs), and at
// info level when a warned count has cleared.
func (w *staleSaveWatch) observe(log logr.Logger, count int) {
	switch {
	case !w.warned && count >= staleSaveWarnThreshold:
		w.warned = true
		slog.New(logr.ToSlogHandler(log)).Warn("clock floor saves keep being refused as stale; the stored record is behind the floor until a save goes through",
			"consecutiveRefusals", count)
	case w.warned && count == 0:
		w.warned = false
		log.Info("clock floor saves go through again")
	}
}

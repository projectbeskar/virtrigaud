//go:build !virtrigaud_dev || !linux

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
	"context"
	"errors"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

// hostHelpers: no host helpers in this build or platform.
type hostHelpers struct{}

// checkHostHelpers: a release build (which refuses the flag) and a
// development build on a platform other than Linux have no host helpers;
// asking to identify them is refused rather than ignored.
func (d *daemon) checkHostHelpers(context.Context) (*hostHelpers, error) {
	if m := d.o.Config.DevHostHelper; m == config.HostHelperIdentify || m == config.HostHelperStorage {
		return nil, errors.New("host helpers are not supported by this build or platform")
	}
	return nil, nil
}

// scopeJournalOptions: no VM scope records in this build or platform.
func scopeJournalOptions(_ string, o journal.Options) journal.Options { return o }

//go:build virtrigaud_dev && !linux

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

package pool

import (
	"context"
	"fmt"
)

// Manager is not available on this platform.
type Manager struct{}

// Open always fails on this platform with an error wrapping ErrUnsupported:
// pools need Linux (openat2, OFD locks, statx, sysfs).
func Open(context.Context, Options) (*Manager, error) {
	return nil, fmt.Errorf("%w: storage pools need Linux", ErrUnsupported)
}

// Close does nothing.
func (*Manager) Close() {}

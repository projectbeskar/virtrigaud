//go:build !linux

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

package clockfloor

import "time"

// SystemBootClock is not available off Linux: BootTime always fails with
// ErrUnsupported, so a floor cannot be opened and the host refuses to start.
// It exists so the package builds on development machines.
type SystemBootClock struct{}

// BootTime returns ErrUnsupported.
func (SystemBootClock) BootTime() (time.Duration, error) { return 0, ErrUnsupported }

// SystemRawClock is not available off Linux: RawTime always fails with
// ErrUnsupported, so a floor under the corroborated rules cannot be opened.
type SystemRawClock struct{}

// RawTime returns ErrUnsupported.
func (SystemRawClock) RawTime() (time.Duration, error) { return 0, ErrUnsupported }

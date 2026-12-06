//go:build virtrigaud_dev && linux && cgo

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

package server

// CgoEnabled reports a build with cgo. Such a build cannot clear the
// effective capability set on every thread, so the helper refuses to serve
// (vrtg-helper exits 2 at start). It is not a compile failure because the
// race detector, which the development test suite uses, needs cgo; build
// the helper with `make build-helper` (CGO_ENABLED=0).
const CgoEnabled = true

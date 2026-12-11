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

// Package fsx holds the filesystem primitives of the agent's local storage:
// fd-relative path resolution with openat2, or the equivalent component walk
// when the kernel call is unavailable under a seccomp filter such as
// systemd's RestrictSUIDSGID, verify and mutate on one fd, durable helpers
// with a sticky fsync-fault latch, statx with a mandatory birth time,
// extended attributes, exact POSIX ACLs in the agent-owned-file model, a
// label hook, reflink and sparse copy, OFD byte locks and pins, and a
// pre-allocated marker write.
//
// The whole package is part of the development build (virtrigaud_dev): no
// release binary links it. It is Linux-only; on other platforms OpenRoot
// returns an error wrapping ErrUnsupported.
package fsx

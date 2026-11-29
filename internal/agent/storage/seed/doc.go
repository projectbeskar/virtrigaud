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

// Package seed writes the cloud-init NoCloud seed ISO of a binding: a
// deterministic ISO 9660 image, built in process, that holds the files
// user-data, meta-data and, optionally, network-config.
//
// Nothing here touches the file system. Write streams the image to any
// io.Writer (the caller hashes it on the way into seed.iso.part), so no
// plaintext copy of the user data exists anywhere, and no external tool
// (genisoimage, xorriso, mkisofs) is ever run.
//
// # Layout
//
// The image carries the volume label cidata (the label cloud-init's NoCloud
// datasource looks for) in a primary volume descriptor and in a Joliet
// supplementary volume descriptor, and Rock Ridge names on the primary tree,
// so that the lower-case names with hyphens survive whichever way the guest
// kernel reads it. One root directory, no subdirectory, sector size 2048:
//
//	sectors  0-15  system area, zero
//	      16       primary volume descriptor
//	      17       Joliet supplementary volume descriptor (UCS-2, level 3)
//	      18       volume descriptor set terminator
//	      19-20    primary path tables (little- and big-endian)
//	      21-22    Joliet path tables
//	      23       primary root directory (Rock Ridge: SP, RR, PX, TF, NM)
//	      24       Joliet root directory
//	      25-      file data, in the order meta-data, network-config, user-data,
//	               each starting on a sector boundary and taking at least one
//	               sector, even when empty
//
// # Determinism
//
// The same input gives the same bytes: every time stamp is the fixed date
// 2000-01-01 00:00 UTC, every owner is zero, and there is no padding beyond the sector
// boundary. A hash of the image can therefore be recomputed from a request.
//
// # Caps
//
// user-data is at most MaxUserData (1 MiB, the limit the Proxmox provider
// already applies), meta-data at most MaxMetaData and network-config at most
// MaxNetworkConfig. The names are fixed, so the file count (three at most)
// and every name length are fixed too. The largest possible image is far
// below MaxImageSize (16 MiB), which the tests assert.
//
// # Secrets
//
// user-data may carry credentials. No error of this package quotes the
// content of an input, only sizes.
//
// The package is part of the development build (virtrigaud_dev): no release
// binary links it.
package seed

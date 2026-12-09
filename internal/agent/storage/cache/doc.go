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

// Package cache is the per-host agent's image cache: a digest-verified,
// content-addressed store of base images, one per pool, on the pool's own
// filesystem so that disks can be cloned from it.
//
// The package holds:
//
//   - the image source allow-list: structured entries (scheme, exact host,
//     port, path prefix, optional address ranges), default deny, matched on
//     the parsed URL after the refusals of userinfo, fragments, encoded
//     slashes and dot segments;
//   - the fetcher: the agent downloads the image itself over HTTPS (plain
//     HTTP only for an entry that says so), resolving the host once and
//     dialling the checked address, refusing loopback, link-local,
//     unspecified, multicast and the agent's own addresses unless an entry's
//     address ranges name them, re-checking every redirect, with no proxy
//     from the environment, no transparent decompression, a size cap, an idle
//     and a total timeout, and errors that are closed reasons, never the URL;
//   - the cache itself: a publish is an agent-internal operation (its record
//     lives in the stor_internal bucket) that requesters join and wait on,
//     releasing their own slot and binding lock while they wait; a per-pool
//     fetch limit; a per-pool space reservation every free-space check
//     subtracts; a fetch nobody waits for any more is abandoned after a grace
//     period; raw images are published by rename; qcow2 images, only when a
//     converter is configured (Options.Converter, the confined qemu-img run
//     through the storage helper runner), are pre-checked (qemu-img info:
//     no backing image, no external data file, no encryption, a virtual size
//     within the cap), converted to raw into the staging with the output's
//     space reserved, checked agent-only on their own descriptor, hashed and
//     published raw under (source digest, qcow2), the source discarded; any
//     failure discards the staging after the operation's helper leaf was
//     killed, and recovery kills that leaf before it removes or moves
//     anything of an interrupted conversion; a hit is verified against
//     the recorded identity of the file; eviction (least recently used, never
//     a pinned entry), trash and quarantine collection, a rate-limited deep
//     scrub, and start-up recovery of every unfinished cache operation.
//
// Records never hold a URL: a publish records the digest of its URL.
//
// The whole package is part of the development build (virtrigaud_dev): no
// release binary links it. The cache needs Linux; on other platforms Open
// returns an error wrapping ErrUnsupported. Nothing in the agent starts a
// cache yet: the disk bindings that consume it come later.
package cache

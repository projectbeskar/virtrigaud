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

// Package ready is the codec of a binding's READY record, version 2: the
// sealed mirror of a binding's file identities that sits beside its disks.
//
// A READY record is a mirror, not the authority: the authority is the
// binding's record in the agent's store. The package does no file system work.
// It encodes and decodes the record and compares it with facts the caller
// observed (inode numbers, birth times, stamps, sizes and, at boot, the
// seed's SHA-256), so that every rule can be tested without a pool.
//
// # Encoding
//
// The record is JSON in one canonical form: members in the order of the wire
// structs (v first, crc last), no insignificant white space, and every 64-bit
// integer (and the VM's unix uid) a decimal string without sign, leading zero
// or exponent, so that no reader rounds above 2^53. The last member, crc, is
// the CRC-32C (Castagnoli) of the canonical encoding without it. A decoder
// accepts a record only if re-encoding what it read gives the very same
// bytes, which refuses duplicate members, members of another case, escaped
// characters, trailing data and every other non-canonical spelling at once.
// A record is at most MaxSize bytes. A version other than 2 is refused, not
// guessed at.
//
// The CRC detects torn and damaged writes. It is not a MAC and gives no
// protection against anything that can write the file.
//
// # Verification
//
// Verify decodes a record and applies the rules a binding is checked by: it
// names the expected pool, VM and binding; its generation equals the store's
// (newer is journal_behind, older is pool_behind); every file is observed
// with a birth time (a file system that does not return one makes the file
// unverifiable, never a pass), and its inode number, birth time and stamp
// equal the record's; a disk is at least size_min; the seed has exactly the
// recorded size and, at boot, the recorded SHA-256. A record that does not
// decode is unverifiable, which callers treat as a hold, never as absent.
// The caller must pass the store's file identities and seed hash, and the
// record must equal them (store_mismatch); an empty list never verifies. The
// store is the authority, the record its mirror.
//
// Verify does not make the checks that need the file itself: that it is a
// regular file with link count 1, its owner, the exact ACL entry set, the
// SELinux label and the absence of a default ACL on the directory. Those are
// the caller's job, on the same descriptor the observations come from.
//
// # Secrets
//
// A record holds no user data, URL or credential, and no error of this
// package quotes the content of a record.
//
// The package is part of the development build (virtrigaud_dev): no release
// binary links it. cmd/vrtg-agent's release test checks that.
package ready

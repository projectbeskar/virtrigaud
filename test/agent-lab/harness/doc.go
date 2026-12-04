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

// Package harness is the attestation harness of the per-host agent: it lets a
// development build of the real agent (vrtg-agent, executor fakestorage, its
// real bbolt store) start and reach ready with no manager and no Provider
// present, so that power-loss replay tests can start it from crash images of
// its state directory and storage pool.
//
// The harness has three parts:
//
//   - A fixture (Init, Load): a throw-away trust domain, host identity and lab
//     Provider identity (package labpki), and a pristine state directory that
//     a first run of the agent enrolled from the host certificate and that the
//     harness attested once. Crash images are derived from that state.
//   - A harness Provider (Provider): a stand-in for the manager's host ledger
//     that dials the agent as the lab Provider over mutual TLS 1.3, verifies
//     every signed answer exactly as the manager does
//     (hostidentity.VerifyAnswer against the fixture's host identity issuer
//     and the host key's pin), and attests the agent with an attestation grant
//     signed under the fixture's grant anchor, at the agent's own chain
//     position or at a ledger position the caller gives.
//   - An in-process agent runner (StartAgent, RunToStart): the agent's real
//     start-up code (package daemon) with the real signer protocol on a Unix
//     socket, the fakestorage executor and the real store, for CI runners
//     without root. The only host substitutions are the development-build
//     host overrides of daemon.Options (host probe, user ids, trust file
//     owner, inventory root); nothing on the agent's verification of the
//     Provider, the grants or its own store is replaced.
//
// The command test/agent-lab/cmd/vrtg-agent-harness drives these;
// test/agent-lab/harness/README.md documents the interface the replay driver
// builds on.
//
// Every file of this package except this one is compiled only with the
// virtrigaud_dev build tag, and no release binary links it (see
// release_absent_test.go). Without the tag the package is empty.
package harness

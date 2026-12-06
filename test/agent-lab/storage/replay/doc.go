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

// Package replay drives the real agent for storage power-loss replay: the
// workload that records the storage protocols through two dm-log-writes
// devices (Workload), and the observation of one crash state (Observe),
// which starts the agent on the state through the attestation harness and
// reads what it reports and what its pool holds.
//
// It is development-build test tooling (virtrigaud_dev) for Linux, run
// inside disposable test VMs by the guest scripts of this directory's
// parent; its unit tests run without root on a temporary directory.
package replay

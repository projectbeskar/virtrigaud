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

// Package cloudhypervisor is the per-host agent's executor of real
// cloud-hypervisor VMs on the agent's local storage (development builds
// only, Linux only, one host, no networking).
//
// The VM's configuration is sent over the cloud-hypervisor REST API
// (vm.create) and never on the command line: the VMM is started with its API
// socket only, through the VMM interface, and the agent builds the whole
// VmConfig (vCPUs, memory, firmware, the raw root disk, the read-only seed,
// the serial output, no console and no network) from the verified request.
// One typed struct is easier to bound and check than an argv plan, and the
// configuration stays fully determined by the agent.
//
// Plans:
//
//   - Create: prepare-storage (reversible), launch (Once: verify the binding
//     for a boot, spawn the VMM, vm.create), boot (vm.boot, then the check
//     that the VMM locked the verified inodes, then the binding lock is
//     released), wait-running (bounded).
//   - Delete: stop (power button, bounded wait), kill (Irreversible: the
//     VM's leaf is killed and seen empty), storage-delete (Irreversible),
//     forget (the VM record, its uid claim and its runtime directory).
//   - Power on: boot, wait-running. Power off: power-off (vmm.shutdown,
//     then a kill). Reboot: reboot, wait-running. Graceful shutdown:
//     shutdown (power button; a guest that does not stop in time fails the
//     step and is never forced).
//
// cloud-hypervisor opens the disks at vm.boot, not at vm.create. The boot
// handle that keeps the binding locked from its verification until the VMM
// holds its own locks lives in memory only: after an agent restart between
// launch and boot, the boot step kills the never-booted VMM, sees its leaf
// empty, and launches it again under a fresh verification. At no point do
// two VMMs of one VM exist: the VMM interface refuses a spawn into a
// populated leaf, and the executor refuses to launch while a VMM is found.
//
// Each VM gets a unix uid of its own, claimed exclusively on this host from
// the configured range, never shared by two VMs.
package cloudhypervisor

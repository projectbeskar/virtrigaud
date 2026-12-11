//go:build virtrigaud_dev && linux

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

package config

import (
	"errors"

	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
)

// newCloudHypervisor returns the cloudhypervisor executor, keeping its VM
// records and uid claims in dir. It has no VMM until the agent attaches the
// host helpers' one; until then it refuses every step.
func newCloudHypervisor(sc *StorageConfig, dir string) (Executor, error) {
	chc := sc.CloudHypervisor
	if chc == nil {
		return nil, errors.New("the cloudhypervisor executor needs the cloudHypervisor section of the storage configuration")
	}
	runtime := chc.RuntimeDir
	if runtime == "" {
		runtime = DefaultCloudHypervisorRuntimeDir
	}
	return chexec.New(chexec.Options{StateDir: dir, RuntimeDir: runtime, Pool: sc.DefaultPool, UIDBase: sc.VMUIDBase,
		UIDCount: sc.VMUIDCount, Firmware: chc.Firmware, MaxVCPUs: chc.MaxVCPUs, MaxMemoryMiB: chc.MaxMemoryMiB,
		SerialMaxBytes: chc.SerialMaxBytes})
}

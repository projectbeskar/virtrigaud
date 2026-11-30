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

import "github.com/projectbeskar/virtrigaud/internal/agent/executor/fakestorage"

// newFakeStorage returns the fakestorage executor, keeping its fake VMs in
// dir; the agent attaches the storage after it opened the store.
func newFakeStorage(sc *StorageConfig, dir string) (Executor, error) {
	return fakestorage.New(fakestorage.Options{Dir: dir, Pool: sc.DefaultPool, UIDBase: sc.VMUIDBase, UIDCount: sc.VMUIDCount})
}

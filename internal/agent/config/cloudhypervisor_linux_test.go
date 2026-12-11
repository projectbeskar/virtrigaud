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

package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	chexec "github.com/projectbeskar/virtrigaud/internal/agent/executor/cloudhypervisor"
)

func withCH(section string) string {
	return strings.Replace(goodStorage, `"defaultPool"`, `"cloudHypervisor":`+section+`,"defaultPool"`, 1)
}

// The cloudhypervisor executor needs the storage configuration, the host
// helpers in storage mode (its VMMs start through them, and its fence is the
// real one) and the configuration's cloudHypervisor section.
func TestCloudHypervisorExecutorConfig(t *testing.T) {
	dir := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := os.MkdirTemp(home, ".chcfg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtime) })
	good := filepath.Join(dir, "storage.json")
	if err := os.WriteFile(good, []byte(withCH(`{"firmware":"/etc/passwd","runtimeDir":"`+runtime+`","maxVCPUs":4}`)), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"no storage config": {"--executor=cloudhypervisor", "--dev-host-helper=storage"},
		"no host helpers":   {"--executor=cloudhypervisor", "--dev-storage-config=" + good},
		"identify only":     {"--executor=cloudhypervisor", "--dev-storage-config=" + good, "--dev-host-helper=identify"},
	} {
		if err := parse(t, args...).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := parse(t, "--executor=cloudhypervisor", "--dev-storage-config="+good, "--dev-host-helper=storage", "--state-dir="+dir)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	e, err := c.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	ex, ok := e.(*chexec.Executor)
	if !ok {
		t.Fatalf("executor = %T", e)
	}
	if _, err := os.Stat(filepath.Join(dir, config.CloudHypervisorExecutorDirName, "uids")); err != nil {
		t.Errorf("the executor's directory: %v", err)
	}
	if _, err := ex.Describe(t.Context(), "vm-a"); err == nil {
		t.Error("an executor without its VMM answers")
	}

	// Without the section the executor is refused.
	plain := filepath.Join(dir, "plain.json")
	if err := os.WriteFile(plain, []byte(goodStorage), 0o600); err != nil {
		t.Fatal(err)
	}
	c = parse(t, "--executor=cloudhypervisor", "--dev-storage-config="+plain, "--dev-host-helper=storage", "--state-dir="+dir)
	if _, err := c.NewExecutor(); err == nil {
		t.Error("no cloudHypervisor section: accepted")
	}
}

func TestCloudHypervisorSection(t *testing.T) {
	sc, err := config.ParseStorageConfig([]byte(withCH(`{"firmware":"/fw.bin"}`)))
	if err != nil || sc.CloudHypervisor == nil || sc.CloudHypervisor.Firmware != "/fw.bin" {
		t.Fatalf("%+v %v", sc, err)
	}
	for name, sec := range map[string]string{
		"no firmware":       `{}`,
		"relative firmware": `{"firmware":"fw.bin"}`,
		"unclean runtime":   `{"firmware":"/fw.bin","runtimeDir":"/run/../x"}`,
		"serial too large":  `{"firmware":"/fw.bin","serialMaxBytes":1099511627776}`,
		"negative serial":   `{"firmware":"/fw.bin","serialMaxBytes":-1}`,
		"unknown member":    `{"firmware":"/fw.bin","net":true}`,
	} {
		if _, err := config.ParseStorageConfig([]byte(withCH(sec))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

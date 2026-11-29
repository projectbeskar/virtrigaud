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

package main

import (
	"flag"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

// managerSubprocessCustodyArgEnv carries the custody flag the child process
// starts main() with.
const managerSubprocessCustodyArgEnv = "VIRTRIGAUD_TEST_CUSTODY_ARG"

// TestCustodyFlags_DevBuild: a development build registers the custody
// flags and refuses an incomplete set at startup, before connecting to the
// sidecar or the cluster.
func TestCustodyFlags_DevBuild(t *testing.T) {
	if os.Getenv(managerSubprocessEnv) == "1" {
		os.Args = []string{"manager", os.Getenv(managerSubprocessCustodyArgEnv)}
		main()
		return
	}
	fs := flag.NewFlagSet("manager", flag.ContinueOnError)
	var f custody.Flags
	registerCustodyFlags(fs, &f)
	require.NoError(t, fs.Parse([]string{"--" + custody.SocketFlagName + "=/s", "--" + custody.KeySecretFlagName + "=ns/n",
		"--" + custody.IntentKeyFileFlagName + "=/k"}))
	assert.Equal(t, custody.Flags{Socket: "/s", KeySecret: "ns/n", IntentKeyFile: "/k"}, f)
	s, err := loadCustody(custody.Flags{})
	require.NoError(t, err)
	assert.Nil(t, s)

	cmd := exec.Command(os.Args[0], "-test.run=^TestCustodyFlags_DevBuild$") // #nosec G204 -- re-runs this test binary
	cmd.Env = append(os.Environ(), managerSubprocessEnv+"=1",
		managerSubprocessCustodyArgEnv+"=--"+custody.SocketFlagName+"=/run/custody.sock",
		"KUBECONFIG="+t.TempDir()+"/none", "KUBERNETES_SERVICE_HOST=", "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the manager must exit: %s", out)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, string(out), "invalid operation-grant custody")
	assert.Contains(t, string(out), "required together")
}

//go:build !virtrigaud_dev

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

// TestCustodyFlags_ReleaseBuildHasNoFlag: a release build defines none of
// the custody flags, so a release manager started with one stops at flag
// parsing (exit 2, before any cluster connection).
func TestCustodyFlags_ReleaseBuildHasNoFlag(t *testing.T) {
	if os.Getenv(managerSubprocessEnv) == "1" {
		os.Args = []string{"manager", "--" + custody.SocketFlagName + "=/run/custody.sock"}
		main()
		return
	}
	fs := flag.NewFlagSet("manager", flag.ContinueOnError)
	var f custody.Flags
	registerCustodyFlags(fs, &f)
	for _, name := range []string{custody.SocketFlagName, custody.KeySecretFlagName, custody.IntentKeyFileFlagName} {
		assert.Nil(t, fs.Lookup(name), "a release build registers no %s", name)
	}
	s, err := loadCustody(custody.Flags{Socket: "/x"})
	assert.NoError(t, err)
	assert.Nil(t, s)

	cmd := exec.Command(os.Args[0], "-test.run=^TestCustodyFlags_ReleaseBuildHasNoFlag$") // #nosec G204 -- re-runs this test binary
	cmd.Env = append(os.Environ(), managerSubprocessEnv+"=1",
		"KUBECONFIG="+t.TempDir()+"/none", "KUBERNETES_SERVICE_HOST=", "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the manager must exit: %s", out)
	assert.Equal(t, 2, exitErr.ExitCode())
	assert.Contains(t, string(out), "flag provided but not defined: -"+custody.SocketFlagName)
}

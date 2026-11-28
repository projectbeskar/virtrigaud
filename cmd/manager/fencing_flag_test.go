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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// managerSubprocessFencingArgsEnv carries the manager arguments (separated by
// spaces) TestFencingFlags' child process starts main() with.
const managerSubprocessFencingArgsEnv = "VIRTRIGAUD_TEST_FENCING_ARGS"

// TestFencingFlags: the fencing flags stop the manager at startup, before
// any cluster connection, when fencing cannot run: in a release build at
// all; in a development build without --leader-elect or without the
// signer; and the hold or namespace flag without fencing in any build.
func TestFencingFlags(t *testing.T) {
	if os.Getenv(managerSubprocessEnv) == "1" {
		os.Args = append([]string{"manager"}, strings.Fields(os.Getenv(managerSubprocessFencingArgsEnv))...)
		main()
		return
	}
	signer := fencingTestSignerArg(t)
	cases := map[string]string{
		"--" + fencing.DevAuthorityHoldFlagName:           "needs --" + fencing.DevFencingAuthorityFlagName,
		"--" + fencing.DevFencingNamespaceFlagName + "=x": "needs --" + fencing.DevFencingAuthorityFlagName,
	}
	if devgate.Compiled {
		cases["--"+fencing.DevFencingAuthorityFlagName+" "+signer] = "--leader-elect is mandatory"
		cases["--"+fencing.DevFencingAuthorityFlagName+" --leader-elect"] = "needs the development operation signer"
	} else {
		cases["--"+fencing.DevFencingAuthorityFlagName+" --leader-elect"] = "not compiled into this build"
	}
	for args, want := range cases {
		t.Run(args, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestFencingFlags$") // #nosec G204 -- re-runs this test binary
			cmd.Env = append(os.Environ(), managerSubprocessEnv+"=1", managerSubprocessFencingArgsEnv+"="+args,
				"KUBECONFIG="+t.TempDir()+"/none", "KUBERNETES_SERVICE_HOST=", "HOME="+t.TempDir())
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "the manager must exit: %s", out)
			assert.Equal(t, 1, exitErr.ExitCode())
			assert.Contains(t, string(out), "invalid fencing authority flags")
			assert.Contains(t, string(out), want)
		})
	}
}

// fencingManagerOptions installs the lock, releases on cancel and states
// the timing the lock's term-local guard counts.
func TestFencingManagerOptions(t *testing.T) {
	lock, err := fencing.NewLeaseLock(fencing.LeaseLockConfig{
		Client: k8sfake.NewClientset().CoordinationV1(), Namespace: "ns", Identity: "me", Generation: 1, LeaseDuration: fencing.LeaseDuration,
	})
	require.NoError(t, err)
	opts := ctrl.Options{LeaderElection: true}
	fencingManagerOptions(&opts, lock)
	assert.Same(t, lock, opts.LeaderElectionResourceLockInterface)
	assert.True(t, opts.LeaderElectionReleaseOnCancel)
	require.NotNil(t, opts.LeaseDuration)
	assert.Equal(t, fencing.LeaseDuration, *opts.LeaseDuration)
	assert.Equal(t, fencing.RenewDeadline, *opts.RenewDeadline)
	assert.Equal(t, fencing.RetryPeriod, *opts.RetryPeriod)
	assert.Equal(t, fencing.LeaderElectionID, lock.Name())

	dir := t.TempDir()
	missing := filepath.Join(dir, "none")
	ns, err := fencingNamespace("given", missing)
	require.NoError(t, err)
	assert.Equal(t, "given", ns, "outside a pod the flag names the namespace")
	_, err = fencingNamespace("", missing)
	require.Error(t, err)
	file := filepath.Join(dir, "namespace")
	require.NoError(t, os.WriteFile(file, []byte("virtrigaud-system\n"), 0o600))
	ns, err = fencingNamespace("", file)
	require.NoError(t, err)
	assert.Equal(t, "virtrigaud-system", ns)
	ns, err = fencingNamespace("virtrigaud-system", file)
	require.NoError(t, err)
	assert.Equal(t, "virtrigaud-system", ns)
	_, err = fencingNamespace("elsewhere", file)
	require.ErrorContains(t, err, "differs from the pod's namespace")
}

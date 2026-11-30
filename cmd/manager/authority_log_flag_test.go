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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
	"github.com/projectbeskar/virtrigaud/internal/fencing"
)

// TestAuthorityLogFlags: the external authority log's flags stop the
// manager at startup, before any cluster connection: in a release build at
// all; in a development build without the fencing authority, without the
// bucket, or with a retention below the minimum.
func TestAuthorityLogFlags(t *testing.T) {
	if os.Getenv(managerSubprocessEnv) == "1" {
		os.Args = append([]string{"manager"}, strings.Fields(os.Getenv(managerSubprocessFencingArgsEnv))...)
		main()
		return
	}
	bucket := "--" + fencing.DevAuthorityLogBucketFlagName + "=b"
	cases := map[string]string{}
	if devgate.Compiled {
		fenced := "--" + fencing.DevFencingAuthorityFlagName + " --leader-elect " + fencingTestSignerArg(t)
		cases[bucket] = "needs --" + fencing.DevFencingAuthorityFlagName
		cases["--"+fencing.DevAuthorityLogPrefixFlagName+"=x"] = "need --" + fencing.DevAuthorityLogBucketFlagName
		cases[fenced+" "+bucket+" --"+fencing.DevAuthorityLogRetentionFlagName+"=24h"] = "below the minimum"
		cases[fenced+" "+bucket+" --"+fencing.DevAuthorityLogPrefixFlagName+"=/x"] = "leading or trailing slash"
		cases[fenced+" "+bucket+" --"+fencing.DevAuthorityLogEndpointFlagName+"=ftp://h"] = "neither http nor https"
	} else {
		cases[bucket] = "not compiled into this build"
		cases["--"+fencing.DevAuthorityLogCredentialsDirFlagName+"=/x"] = "not compiled into this build"
	}
	for args, want := range cases {
		t.Run(args, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestAuthorityLogFlags$") // #nosec G204 -- re-runs this test binary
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

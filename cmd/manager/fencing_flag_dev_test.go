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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation"
)

// fencingTestSignerArg returns the flag that loads a fresh development
// signer key.
func fencingTestSignerArg(t *testing.T) string {
	t.Helper()
	key := filepath.Join(t.TempDir(), "signer.pem")
	data, err := operation.GenerateDevSignerKey()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(key, data, 0o600))
	return "--" + operation.DevSignerKeyFileFlagName + "=" + key
}

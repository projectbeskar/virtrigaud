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

package fencing

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
)

// The log flags register with their defaults; without a bucket nothing is
// configured and nothing is refused; in a release build any log flag is
// refused; in a development build the rules apply.
func TestLogFlags(t *testing.T) {
	var f LogFlags
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	f.Register(fs, "")
	require.NoError(t, fs.Parse(nil))
	assert.False(t, f.Configured())
	assert.Equal(t, DefaultLogPrefix, f.Prefix)
	assert.Equal(t, DefaultLogRetention, f.Retention)
	require.NoError(t, CheckLogFlags(false, f))
	require.NoError(t, CheckLogFlags(true, f))

	ok := f
	ok.Bucket = "b"
	if !devgate.Compiled {
		require.ErrorIs(t, CheckLogFlags(true, ok), devgate.ErrNotCompiled)
		stray := f
		stray.PathStyle = true
		require.ErrorIs(t, CheckLogFlags(true, stray), devgate.ErrNotCompiled)
		return
	}
	require.NoError(t, CheckLogFlags(true, ok))
	require.Error(t, CheckLogFlags(false, ok))
	for name, mutate := range map[string]func(*LogFlags){
		"no bucket":     func(x *LogFlags) { x.Bucket = "" },
		"empty prefix":  func(x *LogFlags) { x.Prefix = "" },
		"slash prefix":  func(x *LogFlags) { x.Prefix = "a/" },
		"short":         func(x *LogFlags) { x.Retention = time.Hour },
		"bad endpoint":  func(x *LogFlags) { x.Endpoint = "ftp://x" },
		"endpoint path": func(x *LogFlags) { x.Endpoint = "https://x/path" },
	} {
		bad := ok
		bad.CredentialsDir = "/creds"
		mutate(&bad)
		assert.Error(t, CheckLogFlags(true, bad), name)
	}
}

// Static credentials are read from the Secret's files, trimmed, and never
// appear in an error.
func TestReadLogCredentials(t *testing.T) {
	dir := t.TempDir()
	_, _, err := ReadLogCredentials(dir)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, LogCredentialAccessKeyFile), []byte("AKID-secretish\n"), 0o400))
	_, _, err = ReadLogCredentials(dir)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "AKID-secretish")
	require.NoError(t, os.WriteFile(filepath.Join(dir, LogCredentialSecretKeyFile), []byte(" \n"), 0o400))
	_, _, err = ReadLogCredentials(dir)
	require.ErrorContains(t, err, "empty")
	require.NoError(t, os.Remove(filepath.Join(dir, LogCredentialSecretKeyFile)))
	require.NoError(t, os.WriteFile(filepath.Join(dir, LogCredentialSecretKeyFile), []byte("s3cr3t-value\n"), 0o400))
	id, secret, err := ReadLogCredentials(dir)
	require.NoError(t, err)
	assert.Equal(t, "AKID-secretish", id)
	assert.Equal(t, "s3cr3t-value", secret)
}

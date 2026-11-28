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
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/projectbeskar/virtrigaud/internal/operation/custody"
)

// The offline steps produce a custody directory the sidecar serves from;
// the anchor key never lands in it.
func TestRun_InitIssueServe(t *testing.T) {
	root := t.TempDir()
	anchorDir := filepath.Join(root, "anchor")
	keyDir := filepath.Join(root, "secret")
	var out, errb bytes.Buffer
	require.Equal(t, 0, run(context.Background(), []string{"init-anchor", "--out-dir", anchorDir}, &out, &errb), errb.String())
	require.Equal(t, 0, run(context.Background(), []string{"issue", "--anchor-dir", anchorDir, "--trust-domain", "example.org",
		"--generation", "3", "--out-dir", keyDir}, &out, &errb), errb.String())
	entries, err := os.ReadDir(keyDir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.ElementsMatch(t, []string{custody.FileAnchor, custody.IssuerCertFile(3), custody.IssuerKeyFile(3)}, names)
	fi, err := os.Stat(filepath.Join(anchorDir, fileAnchorKey))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	sockDir, err := os.MkdirTemp("", "vrs")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	socket := filepath.Join(sockDir, "s.sock")
	ctx, cancel := context.WithCancel(context.Background())
	var serveErr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"serve", "--socket", socket, "--key-dir", keyDir,
			"--allowed-peer-uid", "-1"}, &out, &serveErr)
	}()
	c := custody.NewClient(socket)
	var gens custody.GenerationsResponse
	require.Eventually(t, func() bool {
		gens, err = c.Generations(context.Background())
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, []uint64{3}, gens.Generations)
	assert.Equal(t, "example.org", gens.TrustDomain)
	cancel()
	assert.Equal(t, 0, <-done)
	assert.Contains(t, serveErr.String(), "not for production use")
	assert.NotContains(t, serveErr.String(), "PRIVATE")
}

func TestRun_Refusals(t *testing.T) {
	var out, errb bytes.Buffer
	assert.Equal(t, 2, run(context.Background(), nil, &out, &errb))
	assert.Equal(t, 2, run(context.Background(), []string{"bogus"}, &out, &errb))
	assert.Equal(t, 1, run(context.Background(), []string{"serve"}, &out, &errb))
	assert.Equal(t, 1, run(context.Background(), []string{"serve", "--socket", "/x", "--key-dir", t.TempDir()}, &out, &errb))
	assert.Equal(t, 1, run(context.Background(), []string{"issue", "--anchor-dir", t.TempDir()}, &out, &errb))
	existing := t.TempDir()
	assert.Equal(t, 1, run(context.Background(), []string{"init-anchor", "--out-dir", existing}, &out, &errb),
		"init-anchor never writes into an existing directory")
	assert.True(t, strings.Contains(errb.String(), "vrtg-authority-signer"))
}

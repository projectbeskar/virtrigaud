//go:build !unix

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

package storage_test

import (
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/storage/s3fake"
)

// refusedEndpoint returns the endpoint of a server that has been closed.
// Unlike the Unix version it does not hold the port, so another process may
// take it in the meantime.
func refusedEndpoint(t *testing.T) string {
	t.Helper()
	srv := s3fake.New("unused")
	endpoint := srv.Endpoint()
	srv.Close()
	return endpoint
}

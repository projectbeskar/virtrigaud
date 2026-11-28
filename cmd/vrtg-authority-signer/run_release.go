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
	"context"
	"fmt"
	"io"

	"github.com/projectbeskar/virtrigaud/internal/devgate"
)

// run refuses: the authority signer exists only in development builds.
func run(_ context.Context, _ []string, _, stderr io.Writer) int {
	_, _ = fmt.Fprintf(stderr, "vrtg-authority-signer: the authority signer is not compiled into this build (it needs the %s build tag)\n",
		devgate.BuildTag)
	return 1
}

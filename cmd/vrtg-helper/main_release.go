//go:build !virtrigaud_dev || !linux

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

// Command vrtg-helper is a privileged host helper of the VirtRigaud per-host
// agent. It exists in development builds only (the virtrigaud_dev build tag,
// on Linux): this build refuses every command and exits 1.
package main

import (
	"fmt"
	"io"
	"os"
)

// refusal is what this build prints for any command.
const refusal = "vrtg-helper is available only in development builds (virtrigaud_dev build tag)"

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

// realMain refuses whatever it is asked.
func realMain(_ []string, _, stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, refusal)
	return 1
}

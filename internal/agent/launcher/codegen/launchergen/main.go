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

// Command launchergen writes the launcher's generated files (the C profile
// table, the selftest probe table and the golden files) under -root, or,
// with -check, fails when one of them is not current.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/codegen"
)

func main() {
	root := flag.String("root", ".", "repository root")
	check := flag.Bool("check", false, "fail when a generated file is not current instead of writing it")
	flag.Parse()
	if err := run(*root, *check); err != nil {
		fmt.Fprintln(os.Stderr, "launchergen:", err)
		os.Exit(1)
	}
}

func run(root string, check bool) error {
	files, err := codegen.Generate()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var stale []string
	for _, n := range names {
		p := filepath.Join(root, filepath.FromSlash(n))
		old, err := os.ReadFile(p) // #nosec G304 -- a generated file under the repository root
		if err == nil && bytes.Equal(old, files[n]) {
			continue
		}
		if check {
			stale = append(stale, n)
			continue
		}
		if err := os.WriteFile(p, files[n], 0o644); err != nil { // #nosec G306 -- a source file
			return err
		}
	}
	// A golden file of a profile that no longer exists is stale too.
	gold, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(codegen.GoldenDir), "*.json"))
	if err != nil {
		return err
	}
	for _, g := range gold {
		rel := filepath.ToSlash(strings.TrimPrefix(g, filepath.Clean(root)+string(filepath.Separator)))
		if _, ok := files[rel]; ok {
			continue
		}
		if check {
			stale = append(stale, rel)
			continue
		}
		if err := os.Remove(g); err != nil {
			return err
		}
	}
	if len(stale) > 0 {
		return fmt.Errorf("generated files are not current (run make generate-launcher-profiles): %s", strings.Join(stale, ", "))
	}
	return nil
}

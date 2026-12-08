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

// Command artefactcheck is the build check of the static qemu-img artefact
// (development builds only; hack/qemu-img-static.sh runs it):
//
//	artefactcheck -file F -manifest M [-print-digest]
//	    refuse F unless it is a static PIE, mode 0711, with the SHA-256
//	    the manifest M declares; with -print-digest, print that (checked)
//	    digest in hex, so a build pins exactly what was checked
//	artefactcheck -file F -write-manifest M -version V [-no-static-check]
//	    write the host-components manifest of F; the static check runs
//	    first unless -no-static-check (the check's own negative control)
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// The qemu-img artefact's names in its manifest.
const (
	component = "qemu-img"
	fileName  = "qemu-img"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "artefactcheck:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("artefactcheck", flag.ContinueOnError)
	file := fs.String("file", "", "the artefact")
	manifest := fs.String("manifest", "", "check the artefact against this manifest")
	write := fs.String("write-manifest", "", "write the artefact's manifest here")
	version := fs.String("version", profile.QemuImgVersion, "the artefact's version (with -write-manifest)")
	noStatic := fs.Bool("no-static-check", false, "skip the static check when writing (negative controls only)")
	printDigest := fs.Bool("print-digest", false, "print the checked digest in hex (with -manifest)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case *file == "":
		return errors.New("-file is required")
	case (*manifest == "") == (*write == ""):
		return errors.New("exactly one of -manifest and -write-manifest")
	case *manifest != "":
		b, err := os.ReadFile(*manifest) // #nosec G304 -- the manifest the build names
		if err != nil {
			return err
		}
		m, err := artefact.ParseManifest(b)
		if err != nil {
			return err
		}
		if m.Component != component {
			return fmt.Errorf("the manifest names component %q, not %q", m.Component, component)
		}
		if err := artefact.Check(*file, m, fileName); err != nil {
			return err
		}
		if *printDigest {
			sum, err := m.FileDigest(fileName)
			if err != nil {
				return err
			}
			fmt.Printf("%x\n", sum)
		}
		return nil
	}
	if !*noStatic {
		f, err := os.Open(*file) // #nosec G304 -- the artefact the build names
		if err != nil {
			return err
		}
		err = artefact.CheckStaticPIE(f)
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	sum, _, err := artefact.Hash(*file)
	if err != nil {
		return err
	}
	m := artefact.NewManifest(component, *version, fmt.Sprintf("qemu-img-%s-x86_64-static", *version), fileName, sum)
	b, err := m.Marshal()
	if err != nil {
		return err
	}
	return os.WriteFile(*write, b, 0o644) // #nosec G306 -- a manifest, read by every host user
}

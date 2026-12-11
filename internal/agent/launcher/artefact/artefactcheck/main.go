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

// Command artefactcheck is the build check of the launcher's workload
// artefacts (development builds only; hack/qemu-img-static.sh and
// hack/cloud-hypervisor-static.sh run it):
//
//	artefactcheck [-component C] -file F -manifest M [-print-digest]
//	    refuse F unless it passes C's check against the manifest M (a
//	    workload: a static PIE, mode 0711; the firmware: a regular file,
//	    mode 0644; both with the SHA-256 M declares, which for a pinned
//	    upstream release must also be the pin); with -print-digest, print
//	    that (checked) digest in hex, so a build pins exactly what was
//	    checked
//	artefactcheck [-component C] -file F -write-manifest M [-version V] [-no-static-check]
//	    write the host-components manifest of F; the static check runs
//	    first for a workload unless -no-static-check (the check's own
//	    negative control), and a pinned upstream release must match its pin
//
// The components are qemu-img (the default, built here), cloud-hypervisor
// (the static release binary) and cloud-hypervisor-firmware (CLOUDHV.fd).
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/artefact"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// component is one artefact kind the check knows.
type component struct {
	// name is the manifest's component and file name.
	name string
	// version is the default manifest version.
	version string
	// artifact names the manifest's artifact for a version.
	artifact func(version string) string
	// pin is the upstream release's SHA-256 ("" for one built here).
	pin string
	// firmware checks a data file instead of a static PIE.
	firmware bool
}

// components are the artefacts the check knows.
var components = map[string]component{
	"qemu-img": {name: "qemu-img", version: profile.QemuImgVersion,
		artifact: func(v string) string { return fmt.Sprintf("qemu-img-%s-x86_64-static", v) }},
	"cloud-hypervisor": {name: "cloud-hypervisor", version: profile.CloudHypervisorVersion,
		artifact: func(v string) string { return fmt.Sprintf("cloud-hypervisor-v%s-x86_64-static", v) },
		pin:      profile.CloudHypervisorReleaseSHA256},
	"cloud-hypervisor-firmware": {name: "CLOUDHV.fd", version: profile.CloudHypervisorFirmwareVersion,
		artifact: func(v string) string { return fmt.Sprintf("cloudhv-firmware-%s", v) },
		pin:      profile.CloudHypervisorFirmwareSHA256, firmware: true},
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "artefactcheck:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("artefactcheck", flag.ContinueOnError)
	comp := fs.String("component", "qemu-img", "the artefact's component")
	file := fs.String("file", "", "the artefact")
	manifest := fs.String("manifest", "", "check the artefact against this manifest")
	write := fs.String("write-manifest", "", "write the artefact's manifest here")
	version := fs.String("version", "", "the artefact's version (with -write-manifest; default the component's)")
	noStatic := fs.Bool("no-static-check", false, "skip the static check when writing (negative controls only)")
	printDigest := fs.Bool("print-digest", false, "print the checked digest in hex (with -manifest)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, ok := components[*comp]
	switch {
	case !ok:
		return fmt.Errorf("unknown component %q", *comp)
	case *file == "":
		return errors.New("-file is required")
	case (*manifest == "") == (*write == ""):
		return errors.New("exactly one of -manifest and -write-manifest")
	case *manifest != "":
		return check(c, *file, *manifest, *printDigest)
	}
	if c.pin != "" {
		if err := artefact.CheckPin(*file, c.pin); err != nil {
			return err
		}
	}
	if !*noStatic && !c.firmware {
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
	v := *version
	if v == "" {
		v = c.version
	}
	m := artefact.NewManifest(c.name, v, c.artifact(v), c.name, sum)
	if c.pin != "" {
		m.Source = artefact.SourceUpstream
	}
	b, err := m.Marshal()
	if err != nil {
		return err
	}
	return os.WriteFile(*write, b, 0o644) // #nosec G306 -- a manifest, read by every host user
}

// check runs c's check of file against the manifest at path.
func check(c component, file, path string, printDigest bool) error {
	b, err := os.ReadFile(path) // #nosec G304 -- the manifest the build names
	if err != nil {
		return err
	}
	m, err := artefact.ParseManifest(b)
	if err != nil {
		return err
	}
	if m.Component != c.name {
		return fmt.Errorf("the manifest names component %q, not %q", m.Component, c.name)
	}
	if c.firmware {
		err = artefact.CheckFirmware(file, m, c.name)
	} else {
		err = artefact.Check(file, m, c.name)
	}
	if err != nil {
		return err
	}
	if c.pin != "" {
		if err := artefact.CheckPin(file, c.pin); err != nil {
			return err
		}
	}
	if printDigest {
		sum, err := m.FileDigest(c.name)
		if err != nil {
			return err
		}
		fmt.Printf("%x\n", sum)
	}
	return nil
}

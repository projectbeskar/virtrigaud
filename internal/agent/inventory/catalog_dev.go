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

package inventory

// The host paths of the development-only components (the units, the helper
// and the launcher's profile table name the same paths; a test compares).
const (
	// HelperPath is the host helper.
	HelperPath = "/usr/lib/virtrigaud/vrtg-helper"
	// LauncherPath is the workload launcher.
	LauncherPath = "/usr/lib/virtrigaud/vrtg-launcher"
	// QemuImgVersion is the static qemu-img's version.
	QemuImgVersion = "10.1.0"
	// QemuImgPath is the static qemu-img.
	QemuImgPath = "/usr/lib/virtrigaud/runtimes/qemu-img/" + QemuImgVersion + "/qemu-img"
)

// devCatalog returns the components of a development build: the host
// helper, the launcher and the static qemu-img. None is required: a host
// without them omits them from its report (it is not reported MISSING), and
// qcow2 images are then refused there. A reported component must be on the
// manager's allow-list, or the host's components are not ready; so a lab
// whose hosts install them lists them first.
func devCatalog() []CatalogEntry {
	return []CatalogEntry{
		{
			Name: "virtrigaud-helper", Range: ">=0.0.0",
			Files:        []CatalogFile{{Name: "vrtg-helper", Path: HelperPath}},
			OverlayPaths: []string{HelperPath[1:]},
		},
		{
			Name: "virtrigaud-launcher", Range: ">=0.0.0",
			Files:        []CatalogFile{{Name: "vrtg-launcher", Path: LauncherPath}},
			OverlayPaths: []string{LauncherPath[1:]},
		},
		{
			Name: "qemu-img", Range: ">=" + QemuImgVersion,
			Files:        []CatalogFile{{Name: "qemu-img", Path: QemuImgPath}},
			OverlayPaths: []string{QemuImgPath[1:]},
		},
	}
}

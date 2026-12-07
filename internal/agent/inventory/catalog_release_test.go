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

package inventory

import "testing"

// TestReleaseCatalogHasNoDevComponents: a release build's catalog carries
// neither the host helper, nor the launcher, nor the static qemu-img.
func TestReleaseCatalogHasNoDevComponents(t *testing.T) {
	for _, e := range DefaultCatalog() {
		switch e.Name {
		case "virtrigaud-helper", "virtrigaud-launcher", "qemu-img":
			t.Errorf("a release catalog lists %s", e.Name)
		}
	}
	if len(DefaultCatalog()) != len(baseCatalog()) {
		t.Fatal("a release catalog is not the base catalog")
	}
}

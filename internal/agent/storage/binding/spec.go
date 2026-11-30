//go:build virtrigaud_dev && linux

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

package binding

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/guard"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/cache"
	"github.com/projectbeskar/virtrigaud/internal/agent/storage/seed"
)

var (
	specVMUIDRE   = regexp.MustCompile(`^[0-9a-z-]{1,128}$`)
	specPoolRE    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	specDataNameR = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

// errSpec reports a BindingSpec that breaks a rule. Its text names the rule,
// never request content.
var errSpec = errors.New("binding spec invalid")

// validate checks the spec's rules. It never quotes the URL or the seed.
func (s *BindingSpec) validate() error {
	switch {
	case !specPoolRE.MatchString(s.Pool):
		return fmt.Errorf("%w: pool name", errSpec)
	case !specVMUIDRE.MatchString(s.VMUID):
		return fmt.Errorf("%w: vm uid", errSpec)
	case len(s.BindingID) != 16:
		return fmt.Errorf("%w: binding id is not 16 bytes", errSpec)
	case s.VMUnixUID == 0:
		return fmt.Errorf("%w: vm unix uid is zero", errSpec)
	case s.Image.URL == "":
		return fmt.Errorf("%w: no image url", errSpec)
	case s.Image.Format != cache.FormatRaw && s.Image.Format != cache.FormatQCOW2:
		return fmt.Errorf("%w: image format", errSpec)
	case s.Image.Digest == [32]byte{}:
		return fmt.Errorf("%w: no image digest", errSpec)
	case s.Seed == nil:
		return fmt.Errorf("%w: no seed", errSpec)
	case len(s.DataDisks) > MaxDataDisks:
		return fmt.Errorf("%w: more than %d data disks", errSpec, MaxDataDisks)
	case s.RootSize > MaxSize && !guard.Off(guard.StorageSizeCap):
		return fmt.Errorf("%w: root size above %d", errSpec, MaxSize)
	}
	seen := map[string]bool{}
	for i, d := range s.DataDisks {
		if !specDataNameR.MatchString(d.Name) || seen[d.Name] {
			return fmt.Errorf("%w: data disk %d name", errSpec, i)
		}
		if d.Size == 0 || (d.Size > MaxSize && !guard.Off(guard.StorageSizeCap)) {
			return fmt.Errorf("%w: data disk %d size", errSpec, i)
		}
		seen[d.Name] = true
	}
	if _, err := seed.Size(s.seedInput()); err != nil {
		return fmt.Errorf("%w: seed: %w", errSpec, err)
	}
	return nil
}

func (s *BindingSpec) seedInput() seed.Input {
	if s.Seed == nil {
		return seed.Input{}
	}
	return seed.Input{UserData: s.Seed.UserData, MetaData: s.Seed.MetaData, NetworkConfig: s.Seed.NetworkConfig}
}

// MaxSize bounds every size of a binding (root disk, data disk): sums of a
// binding's sizes then cannot overflow 64 bits.
const MaxSize uint64 = 1 << 62

// sumSizes adds sizes, reporting false on an overflow.
func sumSizes(sizes ...uint64) (uint64, bool) {
	var t uint64
	for _, s := range sizes {
		if t+s < t {
			return 0, false
		}
		t += s
	}
	return t, true
}

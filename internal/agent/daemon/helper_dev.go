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

package daemon

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostcheck"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/client"
	hsconfig "github.com/projectbeskar/virtrigaud/internal/agent/hostsup/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/hostsup/role"
)

// helperIdentifier identifies a host helper role.
type helperIdentifier interface {
	Identify(ctx context.Context, r role.Role) (*client.Identity, error)
}

// checkHostHelpers identifies every host helper role when
// --dev-host-helper=identify or storage: the helper configuration is read
// (root-owned) and each helper must authenticate as root (with the
// configured label), speak this protocol version, be the role dialled and
// run with the same configuration. With storage the identified helpers are
// then returned for the local storage: nothing asks them before they all
// identified. Off (the default), it does nothing.
func (d *daemon) checkHostHelpers(ctx context.Context) (*hostHelpers, error) {
	mode := d.o.Config.DevHostHelper
	if mode != config.HostHelperIdentify && mode != config.HostHelperStorage {
		return nil, nil
	}
	hc, err := loadHelperConfig(d.o.Probe)
	if err != nil {
		return nil, err
	}
	c := client.New(client.Options{Labels: hc.HelperLabels, ExpectedDigest: hc.Digest()})
	if mode == config.HostHelperIdentify {
		return nil, identifyHelpers(ctx, c, d.log)
	}
	h := newHostHelpers(hc, c, d.log)
	if err := h.identify(ctx, c); err != nil {
		return nil, err
	}
	return h, nil
}

// loadHelperConfig finds and loads the helper configuration; any failure
// is a refusal with reason helper_config.
func loadHelperConfig(p hostcheck.Probe) (*hsconfig.Config, error) {
	path, err := hsconfig.Find(p, hsconfig.DefaultPaths)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", client.ReasonHelperConfig, err)
	}
	hc, err := hsconfig.Load(p, path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", client.ReasonHelperConfig, err)
	}
	return hc, nil
}

// identifyHelpers identifies every role, in order, and returns the first
// failure prefixed with its refusal reason.
func identifyHelpers(ctx context.Context, id helperIdentifier, log logr.Logger) error {
	_, err := identifyAll(ctx, id, log)
	return err
}

// identifyAll is identifyHelpers that also returns each role's identity.
func identifyAll(ctx context.Context, id helperIdentifier, log logr.Logger) (map[role.Role]*client.Identity, error) {
	out := map[role.Role]*client.Identity{}
	for _, r := range role.All() {
		got, err := id.Identify(ctx, r)
		if err != nil {
			return nil, fmt.Errorf("%s: host helper %s: %w", client.Reason(err), r, err)
		}
		log.Info("host helper identified", "role", got.Role, "version", got.HelperVersion,
			"protocol", got.ProtocolVersion, "seccomp_filters", got.SeccompFilters)
		out[r] = got
	}
	return out, nil
}

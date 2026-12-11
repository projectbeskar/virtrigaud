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

package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/projectbeskar/virtrigaud/internal/agent/internal/safefile"
	"github.com/projectbeskar/virtrigaud/internal/hostidentity"
)

// StoragePool is one configured local storage pool.
type StoragePool struct {
	// Name is the pool name.
	Name string `json:"name"`
	// Path is the pool's mount point.
	Path string `json:"path"`
}

// ImageSource is one allowed image source (see the image cache's
// allow-list).
type ImageSource struct {
	// ID names the entry in audit records.
	ID string `json:"id"`
	// Scheme is https (default) or http.
	Scheme string `json:"scheme,omitempty"`
	// Host is the exact host name or IP literal.
	Host string `json:"host"`
	// Port is the port; 0 is the scheme's default.
	Port int `json:"port,omitempty"`
	// PathPrefix is the path prefix, starting and ending with "/".
	PathPrefix string `json:"pathPrefix"`
	// AllowedCIDRs, when set, are the only addresses the entry may dial.
	AllowedCIDRs []string `json:"allowedCIDRs,omitempty"`
}

// StorageConfig is the development storage configuration of the fakestorage
// executor.
type StorageConfig struct {
	// Pools are the configured pools; each is registered with the pool
	// administration command before it is used.
	Pools []StoragePool `json:"pools"`
	// DefaultPool is the pool bindings are placed on.
	DefaultPool string `json:"defaultPool"`
	// Profile is standard (default) or regulated.
	Profile string `json:"profile,omitempty"`
	// ImageSources is the image source allow-list; empty denies every
	// download.
	ImageSources []ImageSource `json:"imageSources,omitempty"`
	// MaxImageBytes caps an image download; 0 is the cache's default.
	MaxImageBytes uint64 `json:"maxImageBytes,omitempty"`
	// MaxVirtualBytes caps the virtual size of a qcow2 image the cache
	// converts (the raw output's size, reserved on the pool before the
	// conversion); 0 is the cache's default (256 GiB). When set it is at
	// least MinVirtualBytes and at most MaxVirtualBytesLimit.
	MaxVirtualBytes uint64 `json:"maxVirtualBytes,omitempty"`
	// VMUIDBase and VMUIDCount are the development VM unix uid range.
	VMUIDBase  uint32 `json:"vmUIDBase"`
	VMUIDCount uint32 `json:"vmUIDCount"`
	// AdminSocket is the pool administration socket; empty is the pool
	// layer's default.
	AdminSocket string `json:"adminSocket,omitempty"`
	// CloudHypervisor configures the cloudhypervisor executor; required by
	// it, ignored by the fakestorage executor.
	CloudHypervisor *CloudHypervisorConfig `json:"cloudHypervisor,omitempty"`
}

// CloudHypervisorConfig is the development configuration of the
// cloudhypervisor executor.
type CloudHypervisorConfig struct {
	// Firmware is the firmware file every VM boots (a clean absolute
	// path).
	Firmware string `json:"firmware"`
	// RuntimeDir holds each VM's runtime directory (API socket directory,
	// serial output); empty is DefaultCloudHypervisorRuntimeDir.
	RuntimeDir string `json:"runtimeDir,omitempty"`
	// MaxVCPUs and MaxMemoryMiB bound a VM's size; zero is the executor's
	// default.
	MaxVCPUs     uint32 `json:"maxVCPUs,omitempty"`
	MaxMemoryMiB uint64 `json:"maxMemoryMiB,omitempty"`
	// SerialMaxBytes bounds a VM's serial output; zero is 1 MiB.
	SerialMaxBytes int64 `json:"serialMaxBytes,omitempty"`
}

// DefaultCloudHypervisorRuntimeDir is the default runtime directory of the
// cloudhypervisor executor, under the agent's runtime directory.
const DefaultCloudHypervisorRuntimeDir = "/run/virtrigaud-agent/ch"

// maxSerialMaxBytes bounds the configurable serial output bound (64 MiB).
const maxSerialMaxBytes = 64 << 20

// maxStoragePools bounds the configured pools: the pools a signed host
// answer can carry (hostidentity.MaxStoragePools).
const maxStoragePools = hostidentity.MaxStoragePools

// Bounds of StorageConfig.MaxVirtualBytes.
const (
	// MinVirtualBytes is the smallest configurable cap (1 MiB).
	MinVirtualBytes uint64 = 1 << 20
	// MaxVirtualBytesLimit is the largest configurable cap: the qemu-img
	// convert profile's output size limit (16 TiB).
	MaxVirtualBytesLimit uint64 = 1 << 44
)

// maxStorageConfigBytes bounds the storage configuration file.
const maxStorageConfigBytes = 64 << 10

var storagePoolNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// LoadStorageConfig reads and checks the storage configuration file: a
// regular file (not through a symbolic link) that group and others cannot
// write, of at most 64 KiB, with no unknown member.
func (c *Config) LoadStorageConfig() (*StorageConfig, error) {
	if c.DevStorageConfig == "" {
		return nil, fmt.Errorf("--%s is not set", FlagDevStorageConfig)
	}
	data, err := safefile.Read(c.DevStorageConfig, safefile.Policy{DenyMode: 0o022, Max: maxStorageConfigBytes})
	if err != nil {
		return nil, fmt.Errorf("read the storage configuration: %w", err)
	}
	return ParseStorageConfig(data)
}

// ParseStorageConfig parses and checks a storage configuration.
func ParseStorageConfig(data []byte) (*StorageConfig, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var sc StorageConfig
	if err := dec.Decode(&sc); err != nil {
		return nil, fmt.Errorf("storage configuration: %w", err)
	}
	if dec.More() {
		return nil, errors.New("storage configuration: trailing data")
	}
	if len(sc.Pools) > maxStoragePools {
		return nil, fmt.Errorf("storage configuration: %d pools, above %d", len(sc.Pools), maxStoragePools)
	}
	seen := map[string]bool{}
	for _, p := range sc.Pools {
		if !storagePoolNameRE.MatchString(p.Name) || seen[p.Name] {
			return nil, fmt.Errorf("storage configuration: pool name %q is invalid or repeated", p.Name)
		}
		if !filepath.IsAbs(p.Path) || filepath.Clean(p.Path) != p.Path || p.Path == "/" {
			return nil, fmt.Errorf("storage configuration: pool %q: the path must be a clean absolute path other than /", p.Name)
		}
		seen[p.Name] = true
	}
	switch {
	case !seen[sc.DefaultPool]:
		return nil, errors.New("storage configuration: the default pool is not configured")
	case sc.Profile != "" && sc.Profile != "standard" && sc.Profile != "regulated":
		return nil, fmt.Errorf("storage configuration: unknown profile %q", sc.Profile)
	case sc.VMUIDBase < 1000 || sc.VMUIDCount == 0 || uint64(sc.VMUIDBase)+uint64(sc.VMUIDCount) > 1<<31:
		return nil, errors.New("storage configuration: the VM uid range must be non-empty, start at 1000 or above and end below 2^31")
	case sc.AdminSocket != "" && (!filepath.IsAbs(sc.AdminSocket) || filepath.Clean(sc.AdminSocket) != sc.AdminSocket):
		return nil, errors.New("storage configuration: the admin socket must be a clean absolute path")
	case sc.MaxVirtualBytes != 0 && (sc.MaxVirtualBytes < MinVirtualBytes || sc.MaxVirtualBytes > MaxVirtualBytesLimit):
		return nil, fmt.Errorf("storage configuration: maxVirtualBytes %d is outside [%d, %d]", sc.MaxVirtualBytes, MinVirtualBytes, MaxVirtualBytesLimit)
	}
	if chc := sc.CloudHypervisor; chc != nil {
		clean := func(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" }
		switch {
		case !clean(chc.Firmware):
			return nil, errors.New("storage configuration: cloudHypervisor.firmware must be a clean absolute path")
		case chc.RuntimeDir != "" && !clean(chc.RuntimeDir):
			return nil, errors.New("storage configuration: cloudHypervisor.runtimeDir must be a clean absolute path")
		case chc.SerialMaxBytes < 0 || chc.SerialMaxBytes > maxSerialMaxBytes:
			return nil, fmt.Errorf("storage configuration: cloudHypervisor.serialMaxBytes must be between 0 and %d", maxSerialMaxBytes)
		}
	}
	return &sc, nil
}

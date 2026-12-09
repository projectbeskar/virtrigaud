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

package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/config"
	"github.com/projectbeskar/virtrigaud/internal/agent/launcher/profile"
)

// TestStorageConfigMaxVirtualBytes: maxVirtualBytes is optional (0: the
// cache's default) and, when set, between MinVirtualBytes and
// MaxVirtualBytesLimit, which is the qemu-img convert profile's output cap.
func TestStorageConfigMaxVirtualBytes(t *testing.T) {
	if config.MaxVirtualBytesLimit != profile.MaxQemuImgOutputBytes {
		t.Fatalf("the configurable limit %d is not the convert profile's output cap %d", config.MaxVirtualBytesLimit, profile.MaxQemuImgOutputBytes)
	}
	with := func(v uint64) string {
		return strings.Replace(goodStorage, `"defaultPool"`, fmt.Sprintf(`"maxVirtualBytes":%d,"defaultPool"`, v), 1)
	}
	sc, err := config.ParseStorageConfig([]byte(goodStorage))
	if err != nil || sc.MaxVirtualBytes != 0 {
		t.Fatalf("unset: %+v %v", sc, err)
	}
	for _, v := range []uint64{config.MinVirtualBytes, 64 << 30, config.MaxVirtualBytesLimit} {
		sc, err := config.ParseStorageConfig([]byte(with(v)))
		if err != nil || sc.MaxVirtualBytes != v {
			t.Errorf("%d: %+v %v", v, sc, err)
		}
	}
	for _, v := range []uint64{1, config.MinVirtualBytes - 1, config.MaxVirtualBytesLimit + 1} {
		if _, err := config.ParseStorageConfig([]byte(with(v))); err == nil {
			t.Errorf("%d: accepted", v)
		}
	}
}

const goodStorage = `{"pools":[{"name":"pool-a","path":"/srv/pool-a"}],"defaultPool":"pool-a","vmUIDBase":200000,"vmUIDCount":1000,
"imageSources":[{"id":"mirror","host":"mirror.example.org","pathPrefix":"/images/"}]}`

// manyPools is n pool entries other than pool-a.
func manyPools(n int) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"name":"p%d","path":"/srv/p%d"}`, i, i)
	}
	return b.String()
}

func TestParseStorageConfig(t *testing.T) {
	sc, err := config.ParseStorageConfig([]byte(goodStorage))
	if err != nil {
		t.Fatal(err)
	}
	if sc.DefaultPool != "pool-a" || len(sc.ImageSources) != 1 {
		t.Fatalf("parsed %+v", sc)
	}
	if _, err := config.ParseStorageConfig([]byte(strings.Replace(goodStorage, `"pools":[`, `"pools":[`+manyPools(31)+`,`, 1))); err != nil {
		t.Fatalf("32 pools refused: %v", err)
	}
	for name, bad := range map[string]string{
		"unknown member":   strings.Replace(goodStorage, `"defaultPool"`, `"extra":1,"defaultPool"`, 1),
		"no default pool":  strings.Replace(goodStorage, `"defaultPool":"pool-a"`, `"defaultPool":"pool-b"`, 1),
		"relative path":    strings.Replace(goodStorage, `/srv/pool-a`, `srv/pool-a`, 1),
		"bad pool name":    strings.Replace(goodStorage, `"name":"pool-a"`, `"name":"Pool A"`, 1),
		"empty uid range":  strings.Replace(goodStorage, `"vmUIDCount":1000`, `"vmUIDCount":0`, 1),
		"low uid base":     strings.Replace(goodStorage, `"vmUIDBase":200000`, `"vmUIDBase":10`, 1),
		"unknown profile":  strings.Replace(goodStorage, `"defaultPool"`, `"profile":"other","defaultPool"`, 1),
		"trailing content": goodStorage + `{}`,
		"too many pools":   strings.Replace(goodStorage, `"pools":[`, `"pools":[`+manyPools(32)+`,`, 1),
	} {
		if _, err := config.ParseStorageConfig([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFakeStorageExecutorNeedsItsConfig(t *testing.T) {
	if err := parse(t, "--executor=fakestorage").Validate(); err == nil {
		t.Fatal("fakestorage without --dev-storage-config is accepted")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "storage.json")
	if err := os.WriteFile(p, []byte(goodStorage), 0o600); err != nil {
		t.Fatal(err)
	}
	c := parse(t, "--executor=fakestorage", "--dev-storage-config="+p, "--state-dir="+dir)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.NewExecutor(); err != nil {
		t.Fatal(err)
	}
}

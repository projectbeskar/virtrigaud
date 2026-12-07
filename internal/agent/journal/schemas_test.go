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

package journal_test

import (
	"context"
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
)

func TestSchemas_StrictlyIncreasingAndGapFree(t *testing.T) {
	if err := journal.CheckSchemasForTest(); err != nil {
		t.Fatal(err)
	}
	s := journal.Schemas()
	if s[0].Version != journal.SchemaVersion {
		t.Fatalf("the first schema is %d, the binary's default is %d", s[0].Version, journal.SchemaVersion)
	}
	if got := journal.StorageMigration(); got.ToVersion != journal.SchemaStorage || got.MinReader != journal.SchemaStorage {
		t.Fatalf("storage migration = %+v", got)
	}
	// The fencing schema leaves min_reader_version where it is: an agent
	// without fencing cannot load a fencing-mode certificate, so it never
	// serves the records the schema adds.
	if got := journal.FencingMigration(); got.ToVersion != journal.SchemaFencing || got.MinReader != 0 || got.Apply != nil {
		t.Fatalf("fencing migration = %+v", got)
	}
	// The VM scope schema likewise: its first record raises it.
	if got := journal.VMScopeMigration(); got.ToVersion != journal.SchemaVMScope || got.MinReader != 0 || got.Apply != nil {
		t.Fatalf("VM scope migration = %+v", got)
	}
}

// A fresh store written at the storage schema records the raised
// min_reader_version at once, not only after a migration: an older reader
// must refuse it.
func TestSchemas_FreshStoreRaisesMinReader(t *testing.T) {
	e := newEnv(t)
	e.opts.SchemaVersion = journal.SchemaStorage
	e.opts.ReaderMax = journal.SchemaStorage
	e.opts.Migrations = []journal.Migration{journal.StorageMigration()}
	s := e.ready()
	info, err := s.Schema(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.SchemaVersion != journal.SchemaStorage || info.MinReaderVersion != journal.SchemaStorage {
		t.Fatalf("schema = %+v, want both %d", info, journal.SchemaStorage)
	}
	_ = s.Close()
	// A binary without the storage schema refuses it.
	o := journal.Options{Dir: e.dir, FS: e.mem, Buckets: []string{testBucket}}
	if _, err := journal.Open(context.Background(), o); !errors.Is(err, journal.ErrSchemaTooNew) {
		t.Fatalf("older reader: err = %v, want ErrSchemaTooNew", err)
	}
}

// A store made by the default binary is migrated to the storage schema, which
// raises min_reader_version, and an older reader is then refused.
func TestSchemas_MigrationRaisesMinReader(t *testing.T) {
	e := newEnv(t)
	s := e.ready()
	put(t, s, "a", "1")
	info, _ := s.Schema(context.Background())
	if info.SchemaVersion != journal.SchemaVersion || info.MinReaderVersion != journal.MinReaderVersion {
		t.Fatalf("default schema = %+v", info)
	}
	_ = s.Close()

	e.opts.SchemaVersion = journal.SchemaStorage
	e.opts.ReaderMax = journal.SchemaStorage
	e.opts.Migrations = []journal.Migration{journal.StorageMigration()}
	s2 := e.ready()
	info, _ = s2.Schema(context.Background())
	if info.SchemaVersion != journal.SchemaStorage || info.MinReaderVersion != journal.SchemaStorage {
		t.Fatalf("migrated schema = %+v", info)
	}
	_ = s2.Close()
	o := journal.Options{Dir: e.dir, FS: e.mem, Buckets: []string{testBucket}}
	if _, err := journal.Open(context.Background(), o); !errors.Is(err, journal.ErrSchemaTooNew) {
		t.Fatalf("older reader: err = %v, want ErrSchemaTooNew", err)
	}
}

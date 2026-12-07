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

package journal

import "fmt"

// Schema numbers of the store, one per feature that changes what an older
// reader must understand. Each feature takes the next free number: the table
// Schemas is the one ordered list of them, and a test asserts that it is
// strictly increasing and has no gap. Nothing in a release build writes a
// schema above SchemaVersion: a feature's migration is registered only by the
// code that uses the feature.
const (
	// SchemaRecords is the first schema with record trailers and the
	// live-state digest.
	SchemaRecords uint32 = 2
	// SchemaStorage is the schema that adds the storage records (the stor_*
	// client buckets). An agent without the storage executor must not open a
	// store that holds them, so it raises min_reader_version.
	SchemaStorage uint32 = 3
	// SchemaFencing is the schema that adds host-scoped fencing (development
	// builds only): the fencing state of fencing-mode enrolments and the
	// accepted and adopted epochs of operation records. Its migration does
	// not raise min_reader_version, so a store with identity-mode
	// enrolments only stays readable by older agents; the transaction that
	// first writes a fencing-mode enrolment raises it to SchemaFencing
	// (Tx.RaiseMinReader), so that from then on an agent without fencing
	// refuses the store instead of serving its operations without the
	// fencing rules.
	SchemaFencing uint32 = 4
	// SchemaVMScope is the schema that adds the VM scope generation
	// records of the host helpers (development builds only): the scope's
	// boot id and cgroup id, so that a scope re-created behind the agent's
	// back is noticed. Its migration does not raise min_reader_version, so
	// an agent that never ran with the helpers can still be rolled back;
	// the transaction that writes the first such record raises it to
	// SchemaVMScope (Tx.RaiseMinReader). From then on, rolling the agent
	// back below this schema needs a fresh store.
	SchemaVMScope uint32 = 5
)

// SchemaOwner names the feature that introduced one schema number.
type SchemaOwner struct {
	// Version is the schema number.
	Version uint32
	// Feature names the feature.
	Feature string
}

// Schemas returns every schema number in ascending order with its owner.
func Schemas() []SchemaOwner {
	return []SchemaOwner{
		{Version: SchemaRecords, Feature: "record trailers and live-state digest"},
		{Version: SchemaStorage, Feature: "storage records"},
		{Version: SchemaFencing, Feature: "host-scoped fencing state"},
		{Version: SchemaVMScope, Feature: "VM scope generation records"},
	}
}

// StorageMigration is the migration to SchemaStorage. It writes nothing: the
// storage buckets are created by Options.Buckets, and the migration only
// raises min_reader_version to the schema number, so that an agent without
// the storage executor refuses the store (ErrSchemaTooNew) instead of
// answering for disks it does not know about.
func StorageMigration() Migration {
	return Migration{ToVersion: SchemaStorage, MinReader: SchemaStorage}
}

// FencingMigration is the migration to SchemaFencing. It writes nothing (the
// operation store creates its fencing bucket through Options.Buckets) and
// leaves min_reader_version where it is; the first fencing-mode enrolment
// raises it (see SchemaFencing).
func FencingMigration() Migration {
	return Migration{ToVersion: SchemaFencing}
}

// VMScopeMigration is the migration to SchemaVMScope. It writes nothing
// (the scope records' bucket comes through Options.Buckets) and leaves
// min_reader_version where it is; the first scope record raises it (see
// SchemaVMScope).
func VMScopeMigration() Migration {
	return Migration{ToVersion: SchemaVMScope}
}

// minReaderFor returns the min_reader_version a new store written at schema
// version v needs: the base one, raised by every migration up to v.
func minReaderFor(v uint32, migrations []Migration) uint32 {
	minReader := MinReaderVersion
	for _, m := range migrations {
		if m.ToVersion <= v && m.MinReader > minReader {
			minReader = m.MinReader
		}
	}
	return minReader
}

// checkSchemas verifies the Schemas table: strictly increasing from
// SchemaRecords with no gap.
func checkSchemas() error {
	for i, o := range Schemas() {
		want := SchemaRecords + uint32(i) // #nosec G115 -- the table has a handful of entries
		if o.Version != want {
			return fmt.Errorf("schema table entry %d is %d (%s), want %d", i, o.Version, o.Feature, want)
		}
	}
	return nil
}

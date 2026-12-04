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

package jcorrupt_test

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/projectbeskar/virtrigaud/test/agent-lab/storage/jcorrupt"
)

// fill writes n records of two buckets, each value tagged with gen.
func fill(t *testing.T, path string, gen string, n int) {
	t.Helper()
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, name := range []string{"a", "b"} {
		if err := db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists([]byte(name))
			if err != nil {
				return err
			}
			for i := 0; i < n; i++ {
				if err := b.Put([]byte(fmt.Sprintf("k%05d", i)), bytes.Repeat([]byte(gen+name), 40)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// records reads every record of the store at path.
func records(t *testing.T, path string) map[string][]byte {
	t.Helper()
	db, err := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	out := map[string][]byte{}
	if err := db.View(func(tx *bolt.Tx) error {
		return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
			return b.ForEach(func(k, v []byte) error {
				out[string(name)+"/"+string(k)] = append([]byte(nil), v...)
				return nil
			})
		})
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// stores returns an older store and a newer copy of it with rewritten
// records.
func stores(t *testing.T) (older, newer string) {
	dir := t.TempDir()
	older, newer = filepath.Join(dir, "older.db"), filepath.Join(dir, "newer.db")
	fill(t, older, "1", 400)
	raw, err := os.ReadFile(older)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newer, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	fill(t, newer, "2", 400)
	return older, newer
}

// clone copies src to a new file and returns it.
func clone(t *testing.T, src string) string {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "copy.db")
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestBitFlipChangesOneBitOfOneRecord(t *testing.T) {
	_, newer := stores(t)
	before := records(t, newer)
	path := clone(t, newer)
	res, err := jcorrupt.Apply(path, jcorrupt.BitFlip, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if res.Shape != jcorrupt.BitFlip || res.Length != 1 || res.Page < 2 {
		t.Fatalf("result %+v", res)
	}
	after := records(t, path)
	changed := 0
	for k, v := range before {
		w := after[k]
		if bytes.Equal(v, w) {
			continue
		}
		changed++
		diff := 0
		for i := range v {
			diff += bits.OnesCount8(v[i] ^ w[i])
		}
		if diff != 1 {
			t.Fatalf("record %s differs in %d bits", k, diff)
		}
	}
	if changed != 1 || len(after) != len(before) {
		t.Fatalf("%d records changed, %d of %d records left", changed, len(after), len(before))
	}
	again, err := jcorrupt.Apply(clone(t, newer), jcorrupt.BitFlip, "", 5)
	if err != nil || again != res {
		t.Fatalf("the same seed chose %+v, then %+v (%v)", res, again, err)
	}
}

func TestZeroSuffixZeroesTheTailOfAUsedPage(t *testing.T) {
	_, newer := stores(t)
	path := clone(t, newer)
	res, err := jcorrupt.Apply(path, jcorrupt.ZeroSuffix, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	orig, _ := os.ReadFile(newer)
	got, _ := os.ReadFile(path)
	if res.Offset%512 != 0 || res.Length == 0 {
		t.Fatalf("result %+v", res)
	}
	end := res.Offset + int64(res.Length)
	if !bytes.Equal(got[res.Offset:end], make([]byte, res.Length)) {
		t.Fatal("the suffix is not zero")
	}
	if bytes.Equal(orig[res.Offset:end], got[res.Offset:end]) {
		t.Fatal("the zeroed suffix held only zeros before: nothing in use was damaged")
	}
	if !bytes.Equal(orig[:res.Offset], got[:res.Offset]) || !bytes.Equal(orig[end:], got[end:]) {
		t.Fatal("bytes outside the suffix changed")
	}
}

func TestStalePagePutsBackTheOlderPage(t *testing.T) {
	older, newer := stores(t)
	path := clone(t, newer)
	res, err := jcorrupt.Apply(path, jcorrupt.StalePage, older, 9)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := os.ReadFile(older)
	got, _ := os.ReadFile(path)
	orig, _ := os.ReadFile(newer)
	end := res.Offset + int64(res.Length)
	if !bytes.Equal(got[res.Offset:end], old[res.Offset:end]) || bytes.Equal(orig[res.Offset:end], old[res.Offset:end]) {
		t.Fatalf("result %+v: the page is not the older, different copy", res)
	}
	if _, err := jcorrupt.Apply(clone(t, newer), jcorrupt.StalePage, newer, 9); !errors.Is(err, jcorrupt.ErrNotApplicable) {
		t.Fatalf("a stale copy identical to the store: %v", err)
	}
}

func TestApplyRefusesAnUnknownShapeOrStore(t *testing.T) {
	_, newer := stores(t)
	if _, err := jcorrupt.Apply(clone(t, newer), "melt", "", 1); err == nil {
		t.Fatal("an unknown shape was applied")
	}
	junk := filepath.Join(t.TempDir(), "junk.db")
	if err := os.WriteFile(junk, bytes.Repeat([]byte{7}, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := jcorrupt.Apply(junk, jcorrupt.BitFlip, "", 1); err == nil {
		t.Fatal("a file that is no store was damaged")
	}
}

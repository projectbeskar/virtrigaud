//go:build !virtrigaud_dev || !linux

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
	"time"

	"github.com/projectbeskar/virtrigaud/internal/agent/journal"
	"github.com/projectbeskar/virtrigaud/internal/agent/opstore"
	"github.com/projectbeskar/virtrigaud/internal/agent/server"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// agentStorage is absent: a release build (and a development build on a
// platform other than Linux) has no local storage.
type agentStorage struct{}

func (d *daemon) newStorage(*hostHelpers) (*agentStorage, error) { return nil, nil }

func (s *agentStorage) journalOptions(o journal.Options) journal.Options { return o }

func (s *agentStorage) beforeDiscard(func() *journal.Store) func(context.Context, []byte) error {
	return nil
}

func (s *agentStorage) stepDeadlines(set map[providerv1.OperationKind]time.Duration) map[providerv1.OperationKind]time.Duration {
	return set
}

func (s *agentStorage) preAttest(context.Context) {}

func (s *agentStorage) start(context.Context, *opstore.Store) error { return nil }

func (s *agentStorage) compact(context.Context, *journal.Store) (int, error) { return 0, nil }

func (s *agentStorage) close(context.Context) {}

// source is nil: the server answers with no pools.
func (s *agentStorage) source() server.StorageSource { return nil }

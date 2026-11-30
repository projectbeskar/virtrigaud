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

package executor_test

import (
	"errors"
	"testing"

	"github.com/projectbeskar/virtrigaud/internal/agent/executor"
	"github.com/projectbeskar/virtrigaud/internal/agent/executor/none"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

func TestCheckPlanOrder(t *testing.T) {
	ps := executor.Step{Name: executor.StepPrepareStorage}
	for _, c := range []struct {
		name string
		plan []executor.Step
		ok   bool
	}{
		{"no storage step", []executor.Step{{Name: "a"}, {Name: "b", Once: true}}, true},
		{"once follows", []executor.Step{{Name: "claim"}, ps, {Name: "spawn", Once: true}, {Name: "boot"}}, true},
		{"irreversible follows", []executor.Step{ps, {Name: "x", Irreversible: true}}, true},
		{"reversible follows", []executor.Step{ps, {Name: "attach"}, {Name: "spawn", Once: true}}, false},
		{"last step", []executor.Step{{Name: "a"}, ps}, false},
		{"storage step once", []executor.Step{{Name: executor.StepPrepareStorage, Once: true}, {Name: "b", Once: true}}, false},
	} {
		err := executor.CheckPlanOrder(c.plan)
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, executor.ErrPlanOrder)) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	for k := range providerv1.OperationKind_name {
		plan, err := none.Executor{}.Plan(providerv1.OperationKind(k))
		if err != nil {
			continue
		}
		if err := executor.CheckPlanOrder(plan); err != nil {
			t.Errorf("none %v: %v", providerv1.OperationKind(k), err)
		}
	}
}

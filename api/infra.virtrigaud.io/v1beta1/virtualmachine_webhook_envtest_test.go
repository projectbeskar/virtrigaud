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

package v1beta1

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// envtestFinalizer is the finalizer the upgrade-safety test puts on its VM.
const envtestFinalizer = "test.infra.virtrigaud.io/hold"

// TestVirtualMachineWebhook_Envtest runs the VirtualMachine validating webhook
// in a real API server with the generated webhook configuration
// (config/webhook/manifests.yaml: failurePolicy Ignore) and the default
// manager configuration (no --max-disk-size). It shows that:
//
//   - a reboot request too far in the future is refused without a disk-size
//     limit, and a disk of any size within the CRD bounds is admitted;
//   - a VM stored with a value the webhook now refuses (here: a reboot request
//     stored while the webhook's clock was ahead, as if no webhook had been
//     installed) can still be relabelled, have its status written, be deleted
//     and have its finalizer removed, while changing that value to another
//     refused value is still refused.
func TestVirtualMachineWebhook_Envtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "..", "config", "webhook")},
		},
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = env.Stop() }()

	// The webhook's clock is the real one plus skew, so a test can store a
	// value the webhook refuses once skew is back to zero.
	var skew atomic.Int64
	clock := func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }

	wio := env.WebhookInstallOptions
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		WebhookServer: webhook.NewServer(webhook.Options{
			Host: wio.LocalServingHost, Port: wio.LocalServingPort, CertDir: wio.LocalServingCertDir,
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	// As SetupVirtualMachineWebhooksWithManager(mgr, nil), with the test clock.
	if err := setupVirtualMachineWebhook(mgr, &VirtualMachineValidator{Reader: mgr.GetClient(), Now: clock}); err != nil {
		t.Fatal(err)
	}
	if err := setupVMClassWebhook(mgr, &VMClassDiskSizeValidator{}); err != nil {
		t.Fatal(err)
	}
	mgrDone := make(chan error, 1)
	go func() { mgrDone <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-mgrDone; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("manager: %v", err)
		}
	}()
	// The configuration's failurePolicy is Ignore, so a request sent before
	// the server serves would be admitted: wait until it serves.
	deadline := time.Now().Add(30 * time.Second)
	for mgr.GetWebhookServer().StartedChecker()(nil) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the webhook server did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vm-webhook-envtest"}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	newVM := func(name string) *VirtualMachine {
		return &VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: VirtualMachineSpec{
				ProviderRef: ObjectRef{Name: "p"},
				ClassRef:    ObjectRef{Name: "small"},
			},
		}
	}
	at := func(d time.Duration) *metav1.Time {
		v := metav1.NewTime(time.Now().Add(d).Truncate(time.Second))
		return &v
	}

	t.Run("a reboot request a year ahead is refused without maxDiskSize", func(t *testing.T) {
		vm := newVM("future")
		vm.Spec.RebootRequestedAt = at(365 * 24 * time.Hour)
		err := c.Create(ctx, vm)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.rebootRequestedAt") {
			t.Fatalf("want an Invalid error on spec.rebootRequestedAt, got %v", err)
		}
	})

	t.Run("no disk-size limit without maxDiskSize", func(t *testing.T) {
		vm := newVM("big")
		vm.Spec.Disks = []DiskSpec{{Name: "data", SizeGiB: 65536}}
		vm.Spec.RebootRequestedAt = at(0)
		if err := c.Create(ctx, vm); err != nil {
			t.Fatalf("want admitted, got %v", err)
		}
	})

	t.Run("an existing VM with a now-refused value is updated and deleted", func(t *testing.T) {
		// Store a reboot request a year ahead, as a cluster without the
		// webhook could have: the webhook's clock is a year and a day ahead.
		skew.Store(int64(366 * 24 * time.Hour))
		vm := newVM("legacy")
		vm.Finalizers = []string{envtestFinalizer}
		vm.Spec.RebootRequestedAt = at(365 * 24 * time.Hour)
		if err := c.Create(ctx, vm); err != nil {
			t.Fatalf("create with the clock ahead: %v", err)
		}
		skew.Store(0)

		// Changing it to another far-future value is refused: the webhook
		// is serving and checks a changed value.
		changed := vm.DeepCopy()
		changed.Spec.RebootRequestedAt = at(400 * 24 * time.Hour)
		if err := c.Update(ctx, changed); !apierrors.IsInvalid(err) {
			t.Fatalf("want the changed reboot request refused, got %v", err)
		}

		// A label change keeps the stored value: admitted.
		if err := c.Get(ctx, client.ObjectKeyFromObject(vm), vm); err != nil {
			t.Fatal(err)
		}
		vm.Labels = map[string]string{"team": "a"}
		if err := c.Update(ctx, vm); err != nil {
			t.Fatalf("label update refused: %v", err)
		}

		// A status write (the status subresource) is admitted.
		vm.Status.Message = "observed"
		if err := c.Status().Update(ctx, vm); err != nil {
			t.Fatalf("status update refused: %v", err)
		}

		// Deletion is admitted and the finalizer removal completes it.
		if err := c.Delete(ctx, vm); err != nil {
			t.Fatalf("delete refused: %v", err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(vm), vm); err != nil {
			t.Fatal(err)
		}
		if vm.DeletionTimestamp.IsZero() {
			t.Fatal("want the VM marked for deletion")
		}
		vm.Finalizers = nil
		if err := c.Update(ctx, vm); err != nil {
			t.Fatalf("finalizer removal refused: %v", err)
		}
		err := c.Get(ctx, client.ObjectKeyFromObject(vm), &VirtualMachine{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("want the VM gone, got %v", err)
		}
	})
}

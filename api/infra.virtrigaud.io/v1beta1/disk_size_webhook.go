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
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The VMClass disk-size webhook refuses, at admission, a
// spec.diskDefaults.size above the manager-wide ceiling (--max-disk-size).
// That optional policy limit is its only check, so the chart renders its
// configuration only when the ceiling is set; the manager serves it whenever
// webhooks are on (admitting everything without a ceiling), so a
// configuration generated from the marker below never points at a path
// nobody serves. It checks only the administrator's ceiling, not a
// Provider's own lower ProviderMaxDiskSizeAnnotation (a VMClass is not tied
// to a Provider): the controllers enforce both before the provider call that
// would create or grow a disk, and they are the enforcement that holds when
// webhooks are off.
//
// The VirtualMachine side of the ceiling is one of the checks of the
// VirtualMachine validating webhook (virtualmachine_webhook.go).
//
// Only GROWTH beyond the ceiling is refused: an object stored with a larger
// size before the ceiling was set (or lowered) can still be updated as long as
// that size does not grow, so its finalizers, labels and other fields stay
// editable and nothing is shrunk.

// +kubebuilder:webhook:path=/validate-infra-virtrigaud-io-v1beta1-vmclass,mutating=false,failurePolicy=fail,sideEffects=None,groups=infra.virtrigaud.io,resources=vmclasses,verbs=create;update,versions=v1beta1,name=vvmclass-disksize.kb.io,admissionReviewVersions=v1

// VMClassDiskSizeValidator refuses a VMClass whose spec.diskDefaults.size is
// above MaxDiskSize, or grows beyond it. It never mutates and returns no
// warnings.
// +kubebuilder:object:generate=false
type VMClassDiskSizeValidator struct {
	// MaxDiskSize is the manager-wide disk-size ceiling (--max-disk-size);
	// nil admits every size.
	MaxDiskSize *resource.Quantity
}

var _ webhook.CustomValidator = &VMClassDiskSizeValidator{}

// setupVMClassWebhook registers v as the VMClass disk-size webhook.
func setupVMClassWebhook(mgr ctrl.Manager, v *VMClassDiskSizeValidator) error {
	if err := ctrl.NewWebhookManagedBy(mgr).
		For(&VMClass{}).
		WithValidator(v).
		Complete(); err != nil {
		return fmt.Errorf("register the VMClass disk-size webhook: %w", err)
	}
	return nil
}

// diskSizeLimitDetail is the field error detail of a size above the ceiling.
func diskSizeLimitDetail(limit resource.Quantity) string {
	return fmt.Sprintf("exceeds the disk-size limit %s set by the cluster administrator (--max-disk-size); "+
		"a disk can be created or grown only up to the limit", limit.String())
}

// ValidateCreate refuses a VMClass whose spec.diskDefaults.size is above the
// ceiling.
func (v *VMClassDiskSizeValidator) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	class, ok := obj.(*VMClass)
	if !ok {
		return nil, fmt.Errorf("expected a VMClass object but got %T", obj)
	}
	return nil, v.validate(nil, class)
}

// ValidateUpdate refuses a VMClass update that sets spec.diskDefaults.size
// above the ceiling and above what it was. A class already above it that keeps
// (or lowers) its size is admitted.
func (v *VMClassDiskSizeValidator) ValidateUpdate(_ context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	class, ok := newObj.(*VMClass)
	if !ok {
		return nil, fmt.Errorf("expected a VMClass object but got %T", newObj)
	}
	old, ok := oldObj.(*VMClass)
	if !ok {
		return nil, fmt.Errorf("expected a VMClass object but got %T", oldObj)
	}
	return nil, v.validate(old, class)
}

// ValidateDelete always admits.
func (v *VMClassDiskSizeValidator) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// validate checks class's spec.diskDefaults.size against the ceiling; old
// (nil on create) supplies the size it already had.
func (v *VMClassDiskSizeValidator) validate(old, class *VMClass) error {
	if v.MaxDiskSize == nil {
		return nil
	}
	req, ok := ClassDiskSizeRequest(class)
	if !ok || req.Size.Cmp(*v.MaxDiskSize) <= 0 {
		return nil
	}
	if prev, had := ClassDiskSizeRequest(old); had && prev.Size.Cmp(req.Size) >= 0 {
		return nil
	}
	return apierrors.NewInvalid(GroupVersion.WithKind("VMClass").GroupKind(), class.Name, field.ErrorList{field.Invalid(
		field.NewPath("spec", "diskDefaults", "size"), req.Size.String(), diskSizeLimitDetail(*v.MaxDiskSize))})
}

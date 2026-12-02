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

package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
)

// These specs run VMImage spec.source.http.format against a real API server
// with the generated CRD: raw and qcow2 are admitted, every other format is
// refused, and an unset format stays unset (no default).
var _ = Describe("VMImage source.http.format (envtest)", func() {
	ctx := context.Background()
	var ns string

	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "img-http-format-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, n) })
		ns = n.Name
	})

	httpImage := func(name string, format infravirtrigaudiov1beta1.ImageFormat) *infravirtrigaudiov1beta1.VMImage {
		return &infravirtrigaudiov1beta1.VMImage{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: infravirtrigaudiov1beta1.VMImageSpec{Source: infravirtrigaudiov1beta1.ImageSource{
				HTTP: &infravirtrigaudiov1beta1.HTTPImageSource{
					URL:      "https://images.example.com/noble.raw",
					Format:   format,
					Checksum: chTestDigest,
				},
			}},
		}
	}

	It("admits raw and qcow2 and keeps them", func() {
		for _, f := range []infravirtrigaudiov1beta1.ImageFormat{infravirtrigaudiov1beta1.ImageFormatRaw, infravirtrigaudiov1beta1.ImageFormatQCOW2} {
			img := httpImage("img-"+string(f), f)
			Expect(k8sClient.Create(ctx, img)).To(Succeed())
			got := &infravirtrigaudiov1beta1.VMImage{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(img), got)).To(Succeed())
			Expect(got.Spec.Source.HTTP.Format).To(Equal(f))
		}
	})

	It("refuses every other format", func() {
		for _, f := range []infravirtrigaudiov1beta1.ImageFormat{"vmdk", "iso", "ova", "vhd", "QCOW2", "bogus"} {
			err := k8sClient.Create(ctx, httpImage("img-bad", f))
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "format %q: %v", f, err)
			Expect(err.Error()).To(ContainSubstring("spec.source.http.format"))
		}
	})

	It("leaves an unset format unset (no default)", func() {
		// A default would change the source digest of every http image
		// stored before the field existed (imageartifact.SourceDigest).
		img := httpImage("img-unset", "")
		Expect(k8sClient.Create(ctx, img)).To(Succeed())
		got := &infravirtrigaudiov1beta1.VMImage{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(img), got)).To(Succeed())
		Expect(got.Spec.Source.HTTP.Format).To(BeEmpty())
	})
})

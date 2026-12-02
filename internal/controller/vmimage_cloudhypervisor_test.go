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
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

const (
	// chTestDigest is a placeholder SHA-256 digest (64 hex digits).
	chTestDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	// chTestURL is a placeholder public image URL.
	chTestURL = "https://images.example.com/noble.raw"
)

// chTestImage is a VMImage whose http source meets the cloudhypervisor rules,
// with a libvirt block beside it that the cloudhypervisor path must not read.
func chTestImage() *infravirtrigaudiov1beta1.VMImage {
	return &infravirtrigaudiov1beta1.VMImage{
		ObjectMeta: metav1.ObjectMeta{Name: "noble", Namespace: "default"},
		Spec: infravirtrigaudiov1beta1.VMImageSpec{Source: infravirtrigaudiov1beta1.ImageSource{
			HTTP: &infravirtrigaudiov1beta1.HTTPImageSource{
				URL:          chTestURL,
				Format:       infravirtrigaudiov1beta1.ImageFormatQCOW2,
				Checksum:     chTestDigest,
				ChecksumType: infravirtrigaudiov1beta1.ChecksumTypeSHA256,
			},
			Libvirt: &infravirtrigaudiov1beta1.LibvirtImageSource{
				URL:  "https://other.example.com/libvirt-only.qcow2",
				Path: "/var/lib/libvirt/images/libvirt-only.qcow2",
			},
		}},
	}
}

// chTestProvider is a Provider of type t.
func chTestProvider(t infravirtrigaudiov1beta1.ProviderType) *infravirtrigaudiov1beta1.Provider {
	return &infravirtrigaudiov1beta1.Provider{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
		Spec:       infravirtrigaudiov1beta1.ProviderSpec{Type: t},
	}
}

// chBuild builds the Create request of a VM using img on provider.
func chBuild(t *testing.T, provider *infravirtrigaudiov1beta1.Provider, img *infravirtrigaudiov1beta1.VMImage) (contracts.CreateRequest, error) {
	t.Helper()
	s := cloudInitScheme(t)
	r := &VirtualMachineReconciler{Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s}
	vm := &infravirtrigaudiov1beta1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "default"},
		Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
			ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: provider.Name},
			ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "c"},
			ImageRef:    &infravirtrigaudiov1beta1.ObjectRef{Name: img.Name},
		},
	}
	vmClass := &infravirtrigaudiov1beta1.VMClass{
		Spec: infravirtrigaudiov1beta1.VMClassSpec{CPU: 2, Memory: resource.MustParse("2Gi")},
	}
	return r.buildCreateRequest(context.Background(), vm, provider, vmClass, img, nil)
}

// agentImageJSON is the image shape the per-host agent reads from a Create's
// image JSON (internal/agent/executor/fakestorage): these field names are the
// contract between the manager and the agent.
type agentImageJSON struct {
	URL          string
	Format       string
	Checksum     string
	ChecksumType string
}

// A cloudhypervisor Create carries the http source's URL, format and SHA-256
// digest, under the JSON names the agent reads, and nothing from another
// source block.
func TestCloudHypervisorImage_PassesHTTPSourceThrough(t *testing.T) {
	req, err := chBuild(t, chTestProvider(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor), chTestImage())
	require.NoError(t, err)
	assert.Equal(t, contracts.VMImage{URL: chTestURL, Format: "qcow2", Checksum: chTestDigest, ChecksumType: "sha256"}, req.Image)

	b, err := json.Marshal(req.Image)
	require.NoError(t, err)
	var got agentImageJSON
	require.NoError(t, json.Unmarshal(b, &got))
	assert.Equal(t, agentImageJSON{URL: chTestURL, Format: "qcow2", Checksum: chTestDigest, ChecksumType: "sha256"}, got)
	assert.NotContains(t, string(b), "libvirt-only")
	// The exact bytes the agent is tested against
	// (fakestorage.TestSpecFromManagerImageJSON): change both together.
	assert.JSONEq(t, chManagerImageJSON, string(b))
}

// chManagerImageJSON is the image JSON of a cloudhypervisor Create built from
// chTestImage. The agent's executor test decodes the same bytes.
const chManagerImageJSON = `{"TemplateName":"","Path":"","URL":"https://images.example.com/noble.raw",` +
	`"Format":"qcow2","Checksum":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",` +
	`"ChecksumType":"sha256","ImportedDisk":false}`

// An unset format is sent as raw, and the digest is sent in lowercase.
func TestCloudHypervisorImage_DefaultsRawAndLowercasesDigest(t *testing.T) {
	img := chTestImage()
	img.Spec.Source.HTTP.Format = ""
	img.Spec.Source.HTTP.Checksum = strings.ToUpper(chTestDigest)
	req, err := chBuild(t, chTestProvider(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor), img)
	require.NoError(t, err)
	assert.Equal(t, "raw", req.Image.Format)
	assert.Equal(t, chTestDigest, req.Image.Checksum)
}

// A VMImage a cloudhypervisor Provider cannot use is refused as InvalidSpec
// (the VM reports ValidationError, nothing is sent), and the refusal never
// quotes the URL, a header or the authentication.
func TestCloudHypervisorImage_Refusals(t *testing.T) {
	cases := map[string]struct {
		edit func(*infravirtrigaudiov1beta1.VMImage)
		msg  string
	}{
		"no http source": {func(i *infravirtrigaudiov1beta1.VMImage) { i.Spec.Source.HTTP = nil }, chImageNoHTTPSource},
		"missing checksum": {func(i *infravirtrigaudiov1beta1.VMImage) { i.Spec.Source.HTTP.Checksum = "" },
			chImageBadChecksum},
		"short checksum": {func(i *infravirtrigaudiov1beta1.VMImage) { i.Spec.Source.HTTP.Checksum = chTestDigest[:63] },
			chImageBadChecksum},
		"non-hex checksum": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.Checksum = strings.Repeat("g", 64)
		}, chImageBadChecksum},
		"prefixed checksum": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.Checksum = "sha256:" + chTestDigest
		}, chImageBadChecksum},
		"checksumType md5": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.ChecksumType = infravirtrigaudiov1beta1.ChecksumTypeMD5
		}, chImageNoSHA256},
		"checksumType sha512": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.ChecksumType = infravirtrigaudiov1beta1.ChecksumTypeSHA512
		}, chImageNoSHA256},
		"checksumType unset": {func(i *infravirtrigaudiov1beta1.VMImage) { i.Spec.Source.HTTP.ChecksumType = "" },
			chImageNoSHA256},
		"headers": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.Headers = map[string]string{"Authorization": "Bearer canary-h"}
		}, chImageHeadersRefused},
		"basic authentication": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.Authentication = &infravirtrigaudiov1beta1.HTTPAuthentication{
				BasicAuth: &infravirtrigaudiov1beta1.BasicAuthConfig{
					SecretRef: infravirtrigaudiov1beta1.LocalObjectReference{Name: "canary-a"}}}
		}, chImageAuthRefused},
		"empty authentication": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.Authentication = &infravirtrigaudiov1beta1.HTTPAuthentication{}
		}, chImageAuthRefused},
		"userinfo with password": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://user:canary-p@images.example.com/noble.raw"
		}, chImageUserinfoRefused},
		"userinfo without password": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://canary-u@images.example.com/noble.raw"
		}, chImageUserinfoRefused},
		"query token": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/noble.raw?token=canary-q"
		}, chImageQueryRefused},
		"presigned query": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/noble.raw?X-Amz-Signature=canary-s&X-Amz-Credential=canary-c"
		}, chImageQueryRefused},
		"empty query": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/canary-e.raw?"
		}, chImageQueryRefused},
		"fragment": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/canary-f.raw#part"
		}, chImageURLShapeRefused},
		"empty fragment": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/canary-f.raw#"
		}, chImageURLShapeRefused},
		"encoded slash": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/img%2Fcanary-s.raw"
		}, chImageURLShapeRefused},
		"encoded slash lowercase": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/img%2fcanary-s.raw"
		}, chImageURLShapeRefused},
		"encoded backslash": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/img%5Ccanary-b.raw"
		}, chImageURLShapeRefused},
		"raw backslash": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/img\\canary-b.raw"
		}, chImageURLShapeRefused},
		"dot-dot segment": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/img/../canary-d.raw"
		}, chImageURLShapeRefused},
		"dot segment": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/img/./canary-d.raw"
		}, chImageURLShapeRefused},
		"encoded dot-dot segment": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/img/%2e%2E/canary-d.raw"
		}, chImageURLShapeRefused},
		"trailing dot-dot": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.URL = "https://images.example.com/canary-d/.."
		}, chImageURLShapeRefused},
		"no host": {func(i *infravirtrigaudiov1beta1.VMImage) { i.Spec.Source.HTTP.URL = "https:///canary-x" },
			chImageURLInvalid},
		"unparseable": {func(i *infravirtrigaudiov1beta1.VMImage) { i.Spec.Source.HTTP.URL = "https://canary-x\x7f/" },
			chImageURLInvalid},
		"other scheme": {func(i *infravirtrigaudiov1beta1.VMImage) { i.Spec.Source.HTTP.URL = "ftp://canary-x/a" },
			chImageURLInvalid},
		"format vmdk": {func(i *infravirtrigaudiov1beta1.VMImage) {
			i.Spec.Source.HTTP.Format = infravirtrigaudiov1beta1.ImageFormatVMDK
		}, chImageFormatUnsupported},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			img := chTestImage()
			tc.edit(img)
			_, err := chBuild(t, chTestProvider(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor), img)
			require.Error(t, err)
			assert.True(t, contracts.IsInvalidSpec(err), "InvalidSpec: %v", err)
			assert.Equal(t, tc.msg, providerErrorMessage(err))
			reason, _ := providerFailureOutcome(err)
			assert.Equal(t, "ValidationError", reason)
			for _, canary := range []string{"canary", "images.example.com", "libvirt-only", chTestDigest[:16]} {
				assert.NotContains(t, err.Error(), canary)
			}
		})
	}
}

// The other providers are unaffected: an http source (even one with headers,
// authentication, userinfo and no digest) is not read for them, and their own
// source block is used as before.
func TestCloudHypervisorImage_OtherProvidersUnaffected(t *testing.T) {
	unsafe := func() *infravirtrigaudiov1beta1.VMImage {
		img := chTestImage()
		img.Spec.Source.HTTP.URL = "https://user:pw@images.example.com/a.raw"
		img.Spec.Source.HTTP.Checksum = ""
		img.Spec.Source.HTTP.ChecksumType = infravirtrigaudiov1beta1.ChecksumTypeMD5
		img.Spec.Source.HTTP.Headers = map[string]string{"X": "y"}
		img.Spec.Source.HTTP.Authentication = &infravirtrigaudiov1beta1.HTTPAuthentication{}
		return img
	}
	for _, pt := range []infravirtrigaudiov1beta1.ProviderType{
		infravirtrigaudiov1beta1.ProviderTypeLibvirt,
		infravirtrigaudiov1beta1.ProviderTypeVSphere,
		infravirtrigaudiov1beta1.ProviderTypeProxmox,
	} {
		t.Run(string(pt), func(t *testing.T) {
			req, err := chBuild(t, chTestProvider(pt), unsafe())
			require.NoError(t, err)
			// The libvirt block is read as it always was (all three types
			// read every block of the image); the http source is not.
			assert.Equal(t, "https://other.example.com/libvirt-only.qcow2", req.Image.URL)
			assert.Equal(t, "/var/lib/libvirt/images/libvirt-only.qcow2", req.Image.Path)
			assert.NotContains(t, req.Image.URL, "images.example.com")

			httpOnly := unsafe()
			httpOnly.Spec.Source.Libvirt = nil
			req, err = chBuild(t, chTestProvider(pt), httpOnly)
			require.NoError(t, err)
			assert.Empty(t, req.Image.URL)
			assert.Empty(t, req.Image.Checksum)
			assert.Equal(t, "template", req.Image.Format)
		})
	}
}

// URLs the allow-list pre-checks accept are not refused by the mirror: a dot
// inside a segment, an encoded character other than a slash or backslash.
func TestCloudHypervisorImage_URLShapeAccepted(t *testing.T) {
	for _, u := range []string{
		"https://images.example.com/img/noble.v1..raw",
		"https://images.example.com/img/.hidden/noble.raw",
		"https://images.example.com/img/no%20ble.raw",
		"http://images.example.com:8080/img/noble.raw",
	} {
		img := chTestImage()
		img.Spec.Source.HTTP.URL = u
		req, err := chBuild(t, chTestProvider(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor), img)
		require.NoError(t, err, u)
		assert.Equal(t, u, req.Image.URL)
	}
}

// A cloudhypervisor Create is never built from spec.importedDisk, with or
// without a VMImage beside it (the check runs before any imported-disk
// branch); the other provider types still are.
func TestCloudHypervisorImage_ImportedDiskRefused(t *testing.T) {
	s := cloudInitScheme(t)
	r := &VirtualMachineReconciler{Client: fake.NewClientBuilder().WithScheme(s).Build(), Scheme: s}
	vmClass := &infravirtrigaudiov1beta1.VMClass{
		Spec: infravirtrigaudiov1beta1.VMClassSpec{CPU: 2, Memory: resource.MustParse("2Gi")},
	}
	vm := func(withImage bool) *infravirtrigaudiov1beta1.VirtualMachine {
		v := &infravirtrigaudiov1beta1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "default"},
			Spec: infravirtrigaudiov1beta1.VirtualMachineSpec{
				ProviderRef: infravirtrigaudiov1beta1.ObjectRef{Name: "p"},
				ClassRef:    infravirtrigaudiov1beta1.ObjectRef{Name: "c"},
				ImportedDisk: &infravirtrigaudiov1beta1.ImportedDiskRef{
					DiskID: "disk-1", Format: "qcow2", Source: "manual", Path: "/var/lib/libvirt/images/canary-i.qcow2"},
			},
		}
		if withImage {
			v.Spec.ImportedDisk = nil
			v.Spec.ImageRef = &infravirtrigaudiov1beta1.ObjectRef{Name: "noble"}
		}
		return v
	}
	for _, withImage := range []bool{false, true} {
		v := vm(false)
		var img *infravirtrigaudiov1beta1.VMImage
		if withImage {
			img = chTestImage()
		}
		_, err := r.buildCreateRequest(context.Background(), v, chTestProvider(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor), vmClass, img, nil)
		require.Error(t, err)
		assert.True(t, contracts.IsInvalidSpec(err), "%v", err)
		assert.Equal(t, chImportedDiskRefused, providerErrorMessage(err))
		assert.NotContains(t, err.Error(), "canary")
	}

	// The same VM on a libvirt Provider builds its request from the disk.
	req, err := r.buildCreateRequest(context.Background(), vm(false), chTestProvider(infravirtrigaudiov1beta1.ProviderTypeLibvirt), vmClass, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "/var/lib/libvirt/images/canary-i.qcow2", req.Image.Path)

	// A cloudhypervisor VM from a VMImage is not affected.
	_, err = r.buildCreateRequest(context.Background(), vm(true), chTestProvider(infravirtrigaudiov1beta1.ProviderTypeCloudHypervisor), vmClass, chTestImage(), nil)
	require.NoError(t, err)
}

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
	"encoding/hex"
	"net/url"
	"strings"

	infravirtrigaudiov1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/providers/contracts"
)

// The refusals of a VMImage a cloudhypervisor Provider cannot create a VM
// from. They name the field at fault and never quote the URL, a header or a
// digest: a URL may carry a token in its query.
const (
	chImageNoHTTPSource       = "a cloudhypervisor Provider creates VMs only from VMImage spec.source.http, which this image does not set"
	chImageNoSHA256           = "a cloudhypervisor Provider requires VMImage spec.source.http.checksumType sha256"
	chImageBadChecksum        = "a cloudhypervisor Provider requires VMImage spec.source.http.checksum to be a SHA-256 digest (64 hex digits)"
	chImageHeadersRefused     = "a cloudhypervisor Provider does not support VMImage spec.source.http.headers (only public sources are supported)"
	chImageAuthRefused        = "a cloudhypervisor Provider does not support VMImage spec.source.http.authentication (only public sources are supported)"
	chImageUserinfoRefused    = "a cloudhypervisor Provider refuses credentials in VMImage spec.source.http.url (only public sources are supported)"
	chImageURLInvalid         = "VMImage spec.source.http.url is not an absolute http or https URL with a host"
	chImageURLShapeRefused    = "a cloudhypervisor Provider refuses VMImage spec.source.http.url with a fragment, an encoded or raw backslash, an encoded slash, or a dot segment in its path (the agent's image source allow-list refuses them)"
	chImportedDiskRefused     = "a cloudhypervisor Provider does not support VirtualMachine spec.importedDisk; use spec.imageRef with a VMImage http source"
	chImageQueryRefused       = "a cloudhypervisor Provider refuses a query string in VMImage spec.source.http.url (only public sources are supported; presigned or token URLs are not)"
	chImageFormatUnsupported  = "a cloudhypervisor Provider supports VMImage spec.source.http.format raw or qcow2 only"
	chImageSHA256DigestHexLen = 64
)

// cloudHypervisorImage builds the image of a Create for a cloudhypervisor
// Provider from vmImage's spec.source.http, the only source that Provider
// acts on. The other source blocks are never read: a libvirt URL or a vSphere
// template must not become a cloudhypervisor VM's image.
//
// The source must name the image's SHA-256 digest (checksumType sha256 and a
// 64-hex-digit checksum) and must be public: headers, authentication,
// userinfo and a query string in the URL are refused (the agent's image cache
// is shared across tenants by digest, so a credential-gated image must never
// enter it). A refusal is an InvalidSpec error, so the
// VM reports ValidationError and nothing is sent to the Provider.
//
// This is checked here, where the request for that Provider is built, rather
// than at admission: a VMImage does not name a Provider (CEL on the VMImage
// cannot tell a cloudhypervisor use from any other), and a check at VM
// admission would miss a VMImage edited after the VM was admitted. The
// per-host agent checks the digest, the format and the URL again (its image
// source allow-list refuses userinfo).
//
// The returned image carries the URL, the format (raw when unset), the
// lowercase hex digest and the checksum type sha256, in the JSON field names
// the agent reads.
func cloudHypervisorImage(vmImage *infravirtrigaudiov1beta1.VMImage) (contracts.VMImage, error) {
	src := vmImage.Spec.Source.HTTP
	if src == nil {
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageNoHTTPSource, nil)
	}
	if len(src.Headers) > 0 && !mutationOff(guardCHImageNoHeaders) {
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageHeadersRefused, nil)
	}
	if src.Authentication != nil && !mutationOff(guardCHImageNoAuthentication) {
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageAuthRefused, nil)
	}
	u, err := url.Parse(src.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		// The parse error is dropped: a *url.Error quotes the whole URL.
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageURLInvalid, nil)
	}
	if u.User != nil && !mutationOff(guardCHImageNoUserinfo) {
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageUserinfoRefused, nil)
	}
	// A query string may carry a credential (a presigned or token URL). The
	// agent's image cache is shared by digest across tenants, so a private
	// image fetched once could be booted by anyone who knows its digest:
	// only public sources are accepted, and a query is refused.
	if (u.RawQuery != "" || u.ForceQuery) && !mutationOff(guardCHImageNoQuery) {
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageQueryRefused, nil)
	}
	if hasRefusedURLShape(src.URL, u) && !mutationOff(guardCHImageURLShape) {
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageURLShapeRefused, nil)
	}
	if src.ChecksumType != infravirtrigaudiov1beta1.ChecksumTypeSHA256 && !mutationOff(guardCHImageSHA256) {
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageNoSHA256, nil)
	}
	digest := strings.ToLower(src.Checksum)
	if !isSHA256Hex(digest) && !mutationOff(guardCHImageSHA256) {
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageBadChecksum, nil)
	}
	format := src.Format
	switch format {
	case "":
		format = infravirtrigaudiov1beta1.ImageFormatRaw
	case infravirtrigaudiov1beta1.ImageFormatRaw, infravirtrigaudiov1beta1.ImageFormatQCOW2:
	default:
		// The CRD admits raw and qcow2 only; this covers an object stored
		// without that validation.
		return contracts.VMImage{}, contracts.NewInvalidSpecError(chImageFormatUnsupported, nil)
	}
	return contracts.VMImage{
		URL:          src.URL,
		Format:       string(format),
		Checksum:     digest,
		ChecksumType: string(infravirtrigaudiov1beta1.ChecksumTypeSHA256),
	}, nil
}

// isSHA256Hex reports whether s is 64 lowercase hex digits.
func isSHA256Hex(s string) bool {
	if len(s) != chImageSHA256DigestHexLen {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

// hasRefusedURLShape mirrors the cheap pre-checks of the agent's image source
// allow-list (internal/agent/storage/cache), so that a URL the agent would
// refuse is refused here with a ValidationError the user can read: a fragment,
// a percent-encoded '/' or '\' in the path (any case), a raw backslash, or a
// "." or ".." segment in the decoded path (so "%2e%2e" counts).
func hasRefusedURLShape(raw string, u *url.URL) bool {
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return true
	}
	if strings.Contains(raw, "\\") {
		return true
	}
	esc := strings.ToLower(u.EscapedPath())
	if strings.Contains(esc, "%2f") || strings.Contains(esc, "%5c") || strings.Contains(u.Path, "\\") {
		return true
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

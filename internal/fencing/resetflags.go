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

package fencing

import (
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"strings"
)

// The manager flags of the clock-floor reset (development builds with the
// fencing authority).
const (
	// DevResetIssuerFileFlagName names the reset custody's key file (a
	// development reset issuer: operation.GenerateResetIssuer).
	DevResetIssuerFileFlagName = "dev-fencing-reset-issuer-file"
	// DevResetTimeSourceFlagName names an authenticated time source the
	// reset floor is read from, as name=key-file (repeatable).
	DevResetTimeSourceFlagName = "dev-fencing-reset-time-source"
	// DevTimeProofSourceFlagName names an authenticated time source that
	// proves the time to a host in clock probation, as name=key-file
	// (repeatable).
	DevTimeProofSourceFlagName = "dev-fencing-time-proof-source"
	// DevResetSingleTimeSourceFlagName accepts a single reset time source
	// (development and test installs only).
	DevResetSingleTimeSourceFlagName = "dev-fencing-reset-single-time-source"
)

// stringList is a repeatable string flag.
type stringList []string

// String implements flag.Value.
func (l *stringList) String() string { return strings.Join(*l, ",") }

// Set implements flag.Value.
func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

// ResetFlags are the manager flags of the clock-floor reset.
type ResetFlags struct {
	// IssuerFile is the reset custody's key file; empty: approved resets
	// are not carried out.
	IssuerFile string
	// TimeSources are the reset time sources, name=key-file.
	TimeSources []string
	// ProofSources are the time proof sources, name=key-file.
	ProofSources []string
	// SingleTimeSource accepts a single reset time source.
	SingleTimeSource bool
}

// Register registers the flags on fs; devOnly prefixes their usage.
func (f *ResetFlags) Register(fs *flag.FlagSet, devOnly string) {
	fs.StringVar(&f.IssuerFile, DevResetIssuerFileFlagName, "", devOnly+"Key file of the reset custody (a development reset "+
		"issuer, mode 0600 or 0400): approved clock_floor_reset requests are carried out only with it, and hosts pin its "+
		"key (the trust configuration's reset-pins). Needs --"+DevFencingAuthorityFlagName+" and the reset time sources.")
	fs.Var((*stringList)(&f.TimeSources), DevResetTimeSourceFlagName, devOnly+"An authenticated time source a reset "+
		"floor is read from, as name=key-file (an Ed25519 PKCS#8 key; a development stand-in for a Roughtime server or "+
		"an HSM clock). Repeat it: at least two independent sources unless --"+DevResetSingleTimeSourceFlagName+".")
	fs.Var((*stringList)(&f.ProofSources), DevTimeProofSourceFlagName, devOnly+"An authenticated time source that proves "+
		"the time to a host in clock probation, as name=key-file; it must not be one of the reset time sources, or "+
		"probation never ends. Repeatable.")
	fs.BoolVar(&f.SingleTimeSource, DevResetSingleTimeSourceFlagName, false, devOnly+"Accept a single reset time source "+
		"(development and test installs only: that one source alone sets every reset floor).")
}

// Configured reports whether a reset flag is set.
func (f ResetFlags) Configured() bool {
	return f.IssuerFile != "" || len(f.TimeSources) != 0 || len(f.ProofSources) != 0 || f.SingleTimeSource
}

// Check refuses reset flags without the fencing authority, time sources
// without a reset issuer (or the reverse), a malformed name=key-file, a
// name used twice, a proof source that is also a reset time source, and one
// key file named under two names (LoadTimeSources compares the keys
// themselves).
func (f ResetFlags) Check(enabled bool) error {
	if !f.Configured() {
		return nil
	}
	if !enabled {
		return fmt.Errorf("--%s and the reset time sources need --%s", DevResetIssuerFileFlagName, DevFencingAuthorityFlagName)
	}
	if (f.IssuerFile == "") != (len(f.TimeSources) == 0) {
		return fmt.Errorf("--%s and --%s go together", DevResetIssuerFileFlagName, DevResetTimeSourceFlagName)
	}
	seen, paths := map[string]bool{}, map[string]string{}
	for _, v := range append(append([]string(nil), f.TimeSources...), f.ProofSources...) {
		name, path, err := ParseTimeSourceFlag(v)
		if err != nil {
			return err
		}
		if !validSourceName(name) {
			return fmt.Errorf("time source name %q is not a lower-case name", name)
		}
		if seen[name] {
			return fmt.Errorf("time source %q is named twice (a proof source must not be a reset time source)", name)
		}
		seen[name] = true
		if other, ok := paths[path]; ok && !mutationOff(guardResetFlagsKeys) {
			return fmt.Errorf("time sources %q and %q name one key file: one source under two names is not two sources",
				other, name)
		}
		paths[path] = name
	}
	return nil
}

// LoadTimeSources loads the reset time sources and the proof sources.
func (f ResetFlags) LoadTimeSources() (reset, proof []*DevTimeSource, err error) {
	load := func(vs []string) ([]*DevTimeSource, error) {
		var out []*DevTimeSource
		for _, v := range vs {
			name, path, err := ParseTimeSourceFlag(v)
			if err != nil {
				return nil, err
			}
			s, err := LoadDevTimeSource(name, path)
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		return out, nil
	}
	if reset, err = load(f.TimeSources); err != nil {
		return nil, nil, err
	}
	if proof, err = load(f.ProofSources); err != nil {
		return nil, nil, err
	}
	if len(reset) == 0 {
		return nil, nil, errors.New("no reset time source is configured")
	}
	// A host judges a proof source independent of a reset by key as well
	// as by name; one key under two names would still be refused there,
	// but is refused here first, where it is a configuration error.
	keys := map[string]string{}
	for _, s := range append(append([]*DevTimeSource(nil), reset...), proof...) {
		k := hex.EncodeToString(s.KeyDigest())
		if other, ok := keys[k]; ok && !mutationOff(guardResetFlagsKeys) {
			return nil, nil, fmt.Errorf("time sources %q and %q have the same public key: one source under two names is not "+
				"two sources", other, s.Name())
		}
		keys[k] = s.Name()
	}
	return reset, proof, nil
}

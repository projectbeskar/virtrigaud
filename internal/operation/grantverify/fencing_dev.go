//go:build virtrigaud_dev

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

package grantverify

// FencingCompiled reports whether this build implements grant_version 3
// (host-scoped fencing): true, a development build (the virtrigaud_dev
// build tag). A verifier can be configured for FencingGrantVersion, and
// every check in this package applies the version 3 field rules.
const FencingCompiled = true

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

// Command vrtg-authority-signer is the operation-grant authority signer
// sidecar of the manager pod (development builds only, the virtrigaud_dev
// build tag). It holds the generation issuer keys and certifies the leader
// manager's short-lived grant keys over a Unix socket. It also carries the
// offline steps of the Secret minimum: making the authority anchor and
// certifying a generation's issuer. A release build only refuses.
//
// See docs/authority-custody.md.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

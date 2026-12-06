//go:build !linux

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

package peercred

import "net"

// SysReader is the platform reader: it refuses on this platform.
type SysReader struct{}

// NewReader returns a Reader that refuses: peers are read on Linux only.
func NewReader(Options) *SysReader { return &SysReader{} }

// Peer implements Reader: always ErrUnsupported.
func (*SysReader) Peer(*net.UnixConn) (*Peer, error) { return nil, ErrUnsupported }

// ServerUID refuses on this platform.
func ServerUID(*net.UnixConn) (uint32, error) { return 0, ErrUnsupported }

// ServerLabel refuses on this platform.
func ServerLabel(*net.UnixConn) (string, error) { return "", ErrUnsupported }

// DirInode refuses on this platform.
func DirInode(string) (uint64, bool, error) { return 0, false, ErrUnsupported }

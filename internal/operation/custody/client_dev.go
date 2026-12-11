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

package custody

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// clientTimeout bounds one call to the sidecar.
const clientTimeout = 15 * time.Second

// Client calls the authority signer sidecar over its Unix socket.
type Client struct {
	http *http.Client
}

// NewClient returns a client of the sidecar listening at socketPath.
func NewClient(socketPath string) *Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		DisableCompression: true,
		MaxIdleConns:       1,
		IdleConnTimeout:    time.Minute,
	}
	return &Client{http: &http.Client{Transport: transport, Timeout: clientTimeout}}
}

// baseURL is the URL every call is sent to; the host is ignored (the dialer
// connects to the socket).
const baseURL = "http://authority-signer"

// do sends one request and decodes the JSON answer into out.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode the request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	u := baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return fmt.Errorf("build the request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("call the authority signer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("read the authority signer's answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e errorResponse
		_ = json.Unmarshal(data, &e)
		return fmt.Errorf("the authority signer refused (%d): %s", resp.StatusCode, e.Error)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode the authority signer's answer: %w", err)
	}
	return nil
}

// Generations lists the sidecar's certified generations.
func (c *Client) Generations(ctx context.Context) (GenerationsResponse, error) {
	var out GenerationsResponse
	err := c.do(ctx, http.MethodGet, PathGenerations, nil, nil, &out)
	return out, err
}

// Chain returns generation g's issuer and the anchor.
func (c *Client) Chain(ctx context.Context, g uint64) (ChainResponse, error) {
	var out ChainResponse
	err := c.do(ctx, http.MethodGet, PathChain, url.Values{QueryGeneration: {strconv.FormatUint(g, 10)}}, nil, &out)
	return out, err
}

// CertifyGrantKey asks the sidecar to certify the PKIX DER public key pub
// under generation g. The sidecar chooses the validity.
func (c *Client) CertifyGrantKey(ctx context.Context, g uint64, pub []byte) (CertifyResponse, error) {
	var out CertifyResponse
	err := c.do(ctx, http.MethodPost, PathGrantKeys, nil, CertifyRequest{Generation: g, PublicKey: pub}, &out)
	return out, err
}

// SignAuthorityRecord asks the sidecar to sign input, an external authority
// log record's signature input, with generation g's issuer key.
func (c *Client) SignAuthorityRecord(ctx context.Context, g uint64, input []byte) (RecordSignResponse, error) {
	var out RecordSignResponse
	err := c.do(ctx, http.MethodPost, PathAuthorityRecords, nil, RecordSignRequest{Generation: g, Input: input}, &out)
	return out, err
}

// Reload asks the sidecar to load its issuer keys again and returns the
// generations it then holds.
func (c *Client) Reload(ctx context.Context) (GenerationsResponse, error) {
	var out GenerationsResponse
	err := c.do(ctx, http.MethodPost, PathReload, nil, struct{}{}, &out)
	return out, err
}

// Declare declares the generations the sidecar signs at.
func (c *Client) Declare(ctx context.Context, req DeclareRequest) error {
	var out DeclareRequest
	return c.do(ctx, http.MethodPost, PathDeclare, nil, req, &out)
}

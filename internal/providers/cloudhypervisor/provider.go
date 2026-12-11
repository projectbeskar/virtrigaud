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

package cloudhypervisor

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/projectbeskar/virtrigaud/internal/clustered/hostsecret"
	"github.com/projectbeskar/virtrigaud/internal/clustered/inventoryfile"
	"github.com/projectbeskar/virtrigaud/internal/resilience"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// ProviderType is the Provider type this package serves.
const ProviderType = "cloudhypervisor"

// Defaults of Options.
const (
	// DefaultConnectTimeout is how long a call waits for a connection to an
	// agent before the host is answered unavailable.
	DefaultConnectTimeout = 2 * time.Second
	// DefaultCallTimeout is the longest a call to an agent may take.
	DefaultCallTimeout = 20 * time.Second
	// DefaultMaxConnectionAge is the age after which a connection to an
	// agent is replaced.
	DefaultMaxConnectionAge = 30 * time.Minute
	// DefaultInventoryReloadInterval is how often the inventory file is
	// re-read.
	DefaultInventoryReloadInterval = 30 * time.Second
)

// listHostsHelloTimeout bounds the Hello ListHosts makes to a host that has
// none on its current connection.
var listHostsHelloTimeout = 5 * time.Second

// Options configures New.
type Options struct {
	// ClientCertificate is the Provider's identity certificate and key,
	// presented to every agent. Required.
	ClientCertificate tls.Certificate
	// ProviderUID, when set, is the UID of the Provider resource: an agent
	// whose certificate records an enrolment with another Provider is
	// refused.
	ProviderUID string
	// APIVersion is the agent.v1 API version the Provider speaks; zero uses
	// APIVersion. Only tests set it, to stand for another release.
	APIVersion uint32
	// Breaker configures each host's circuit breaker; nil uses
	// DefaultBreakerThreshold and DefaultBreakerReset.
	Breaker *resilience.Config
	// ConnectTimeout bounds how long a call waits for a connection to an
	// agent; zero uses DefaultConnectTimeout.
	ConnectTimeout time.Duration
	// CallTimeout is the longest a call to an agent may take, whatever the
	// caller's deadline; zero uses DefaultCallTimeout. Its expiry counts
	// toward the host's breaker.
	CallTimeout time.Duration
	// MaxConnectionAge is the age after which a connection to an agent is
	// replaced, so that the agent is verified again; zero uses
	// DefaultMaxConnectionAge. A connection is also replaced once the
	// agent's certificate has expired.
	MaxConnectionAge time.Duration
	// InventoryReloadInterval is how often NewFromFile re-reads the
	// inventory file, whether or not the file is watched, and the longest
	// watch cycle of NewFromSecret (each cycle starts from a fresh read of
	// the Secret); zero uses DefaultInventoryReloadInterval.
	InventoryReloadInterval time.Duration
	// InventoryFailClosedAfter is, for NewFromSecret, how long the Provider
	// keeps routing with its last good inventory while it can apply no
	// newer one (the API server unreachable, or an invalid document): past
	// it, every host's connection is closed and every call refused
	// (HOST_UNAVAILABLE, cause InventoryStale) until a valid inventory is
	// applied. Zero uses DefaultInventoryFailClosedAfter; it must be at
	// least two reload intervals.
	InventoryFailClosedAfter time.Duration
	// DialContext, when set, opens the connections to agents.
	DialContext func(ctx context.Context, addr string) (net.Conn, error)
	// Now is the clock agent certificates are judged at; nil uses time.Now.
	Now func() time.Time
	// Logger receives one line per refused host, Hello and inventory
	// change; never request bytes. Nil uses slog.Default().
	Logger *slog.Logger
	// LeaseGate, when set (development builds with host-scoped fencing),
	// stops grants below the epoch the manager's Lease commits for the
	// Provider (leasegate.go); the caller runs it. Nil relays every grant.
	LeaseGate *LeaseGate
}

// Provider is the clustered Provider that routes to per-host agents. It is
// safe for concurrent use.
type Provider struct {
	providerv1.UnimplementedProviderServer
	providerv1.UnimplementedHostAuthorityServer
	opts    Options
	log     *slog.Logger
	pool    *pool
	watcher *inventoryfile.Watcher
	// stopReload ends the periodic inventory re-read; reloadDone is closed
	// when it has.
	stopReload context.CancelFunc
	reloadDone chan struct{}
	// unwatched is set when the inventory file could not be watched.
	unwatched bool
	// secret follows the inventory Secret through the API (NewFromSecret);
	// nil when the inventory comes from a file or from New.
	secret *secretFollower
	// ownerListSlots holds one token for each owner-filtered listing that
	// runs (at most ownerListConcurrency).
	ownerListSlots chan struct{}
}

var (
	_ providerv1.ProviderServer      = (*Provider)(nil)
	_ providerv1.HostAuthorityServer = (*Provider)(nil)
)

// New returns a Provider that fronts the hosts of inv. Nothing is dialed
// until a call needs a host.
func New(opts Options, inv hostsecret.Inventory) (*Provider, error) {
	if len(opts.ClientCertificate.Certificate) == 0 || opts.ClientCertificate.PrivateKey == nil {
		return nil, errors.New("cloudhypervisor: the Provider's client certificate and key are required")
	}
	if opts.APIVersion == 0 {
		opts.APIVersion = APIVersion
	}
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = DefaultConnectTimeout
	}
	if opts.CallTimeout == 0 {
		opts.CallTimeout = DefaultCallTimeout
	}
	if opts.MaxConnectionAge == 0 {
		opts.MaxConnectionAge = DefaultMaxConnectionAge
	}
	if opts.InventoryReloadInterval == 0 {
		opts.InventoryReloadInterval = DefaultInventoryReloadInterval
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	p := &Provider{opts: opts, log: opts.Logger, ownerListSlots: make(chan struct{}, ownerListConcurrency)}
	p.pool = newPool(&p.opts, p.log)
	if err := p.pool.reconcile(inv); err != nil {
		return nil, fmt.Errorf("cloudhypervisor: %w", err)
	}
	return p, nil
}

// Reconcile makes the fronted hosts those of inv (inventoryfile.Reconciler).
// The connection of a host that left inv, or whose endpoint or TLS material
// changed, is closed before Reconcile returns.
func (p *Provider) Reconcile(inv hostsecret.Inventory) error { return p.pool.reconcile(inv) }

// Close stops following the inventory file or Secret, if the Provider does, and
// closes every connection to an agent. It is not safe to call concurrently
// with itself.
func (p *Provider) Close() error {
	var err error
	if p.stopReload != nil {
		p.stopReload()
		<-p.reloadDone
		p.stopReload = nil
	}
	if p.watcher != nil {
		err = p.watcher.Close()
		p.watcher = nil
	}
	p.pool.close()
	return err
}

// Register registers the Provider's gRPC services on s: the Provider service
// (ServiceDesc) and the host authority service (AuthorityServiceDesc), with
// the forwarded methods reading and sending their requests as raw bytes.
func (p *Provider) Register(s grpc.ServiceRegistrar) {
	s.RegisterService(ServiceDesc(), p)
	s.RegisterService(AuthorityServiceDesc(), p)
}

// ServiceDesc is the provider.v1 Provider service description in which every
// forwarded method reads its request as the exact bytes that arrived and
// relays them unchanged. The Provider must be registered with it, not with
// providerv1.RegisterProviderServer: the generated description decodes and
// re-encodes the request, which keeps its meaning but not necessarily its
// bytes.
func ServiceDesc() *grpc.ServiceDesc {
	d := providerv1.Provider_ServiceDesc
	d.Methods = make([]grpc.MethodDesc, len(providerv1.Provider_ServiceDesc.Methods))
	copy(d.Methods, providerv1.Provider_ServiceDesc.Methods)
	for i, m := range d.Methods {
		full := "/" + d.ServiceName + "/" + m.MethodName
		if _, ok := routes[full]; ok {
			d.Methods[i].Handler = rawHandler(full)
		}
	}
	return &d
}

// rawHandler is the handler of a forwarded method: the request is read into
// a raw frame and handed to Provider.handle, through the server's
// interceptors.
func rawHandler(method string) grpc.MethodHandler {
	return func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
		in := &emptypb.Empty{}
		if err := dec(in); err != nil {
			return nil, err
		}
		p, ok := srv.(*Provider)
		if !ok {
			return nil, status.Error(codes.Internal, "the service is not a cloudhypervisor Provider")
		}
		run := func(ctx context.Context, req any) (any, error) {
			frame, ok := req.(*emptypb.Empty)
			if !ok {
				return nil, status.Error(codes.Internal, "an interceptor replaced the request")
			}
			return p.handle(ctx, method, frameBytes(frame))
		}
		if interceptor == nil {
			return run(ctx, in)
		}
		return interceptor(ctx, in, &grpc.UnaryServerInfo{Server: srv, FullMethod: method}, run)
	}
}

// typed serves a forwarded method called with a decoded request (the
// generated service description): the request is encoded again and handled
// as raw bytes, and the answer decoded into resp.
func typed[T proto.Message](ctx context.Context, p *Provider, method string, req proto.Message, resp T) (T, error) {
	var zero T
	b, err := proto.Marshal(req)
	if err != nil {
		return zero, status.Error(codes.InvalidArgument, "the request does not encode")
	}
	out, err := p.handle(ctx, method, b)
	if err != nil {
		return zero, err
	}
	if frame, ok := out.(*emptypb.Empty); ok {
		if err := proto.Unmarshal(frameBytes(frame), resp); err != nil {
			return zero, status.Error(codes.Internal, "the host's answer does not decode")
		}
		return resp, nil
	}
	got, ok := out.(T)
	if !ok {
		return zero, status.Error(codes.Internal, "unexpected answer type")
	}
	return got, nil
}

// Create implements providerv1.ProviderServer.
func (p *Provider) Create(ctx context.Context, req *providerv1.CreateRequest) (*providerv1.CreateResponse, error) {
	return typed(ctx, p, providerv1.Provider_Create_FullMethodName, req, &providerv1.CreateResponse{})
}

// Delete implements providerv1.ProviderServer.
func (p *Provider) Delete(ctx context.Context, req *providerv1.DeleteRequest) (*providerv1.TaskResponse, error) {
	return typed(ctx, p, providerv1.Provider_Delete_FullMethodName, req, &providerv1.TaskResponse{})
}

// Power implements providerv1.ProviderServer.
func (p *Provider) Power(ctx context.Context, req *providerv1.PowerRequest) (*providerv1.TaskResponse, error) {
	return typed(ctx, p, providerv1.Provider_Power_FullMethodName, req, &providerv1.TaskResponse{})
}

// Reconfigure implements providerv1.ProviderServer.
func (p *Provider) Reconfigure(ctx context.Context, req *providerv1.ReconfigureRequest) (*providerv1.TaskResponse, error) {
	return typed(ctx, p, providerv1.Provider_Reconfigure_FullMethodName, req, &providerv1.TaskResponse{})
}

// Describe implements providerv1.ProviderServer.
func (p *Provider) Describe(ctx context.Context, req *providerv1.DescribeRequest) (*providerv1.DescribeResponse, error) {
	return typed(ctx, p, providerv1.Provider_Describe_FullMethodName, req, &providerv1.DescribeResponse{})
}

// TaskStatus implements providerv1.ProviderServer.
func (p *Provider) TaskStatus(ctx context.Context, req *providerv1.TaskStatusRequest) (*providerv1.TaskStatusResponse, error) {
	return typed(ctx, p, providerv1.Provider_TaskStatus_FullMethodName, req, &providerv1.TaskStatusResponse{})
}

// GetHostInfo implements providerv1.ProviderServer.
func (p *Provider) GetHostInfo(ctx context.Context, req *providerv1.GetHostInfoRequest) (*providerv1.HostInfo, error) {
	return typed(ctx, p, providerv1.Provider_GetHostInfo_FullMethodName, req, &providerv1.HostInfo{})
}

// Validate implements providerv1.ProviderServer: the Provider itself is
// healthy while it runs; a host's health is reported per host (ListHosts).
// Its message says when the inventory file is not watched, and when no
// inventory was applied from the Secret for a while; it is not Ok while the
// Provider refuses every host for a stale inventory (fail-closed).
func (p *Provider) Validate(context.Context, *providerv1.ValidateRequest) (*providerv1.ValidateResponse, error) {
	msg := fmt.Sprintf("fronting %d hosts", len(p.pool.ids()))
	if p.unwatched {
		msg += fmt.Sprintf("; the host inventory file is not watched: changes are picked up by its re-read every %s",
			p.opts.InventoryReloadInterval)
	}
	msg += p.secretStaleness()
	return &providerv1.ValidateResponse{Ok: !p.inventoryFailedClosed(), Message: msg}, nil
}

// ListHosts implements providerv1.ProviderServer: every fronted host, from
// the inventory, READY when its agent passed its Hello on the current
// transport and its breaker is not open. Hosts with no Hello on their
// current transport get one first, all at once, within an overall
// listHostsHelloTimeout.
func (p *Provider) ListHosts(ctx context.Context, _ *providerv1.ListHostsRequest) (*providerv1.ListHostsResponse, error) {
	var entries []*hostEntry
	for _, id := range p.pool.ids() {
		if e, ok := p.pool.get(id); ok {
			entries = append(entries, e)
		}
	}
	hctx, cancel := context.WithTimeout(ctx, listHostsHelloTimeout)
	var wg sync.WaitGroup
	for _, e := range entries {
		if made, _ := e.currentHello(); made {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = p.pool.helloed(hctx, e)
		}()
	}
	wg.Wait()
	cancel()
	resp := &providerv1.ListHostsResponse{}
	for _, e := range entries {
		health := providerv1.HostHealth_HOST_HEALTH_NOT_READY
		if e.ready() {
			health = providerv1.HostHealth_HOST_HEALTH_READY
		}
		e.mu.Lock()
		labels := make(map[string]string, len(e.spec.Labels))
		for k, v := range e.spec.Labels {
			labels[k] = v
		}
		e.mu.Unlock()
		resp.Hosts = append(resp.Hosts, &providerv1.HostInfo{Id: e.id, Health: health, Labels: labels})
	}
	return resp, nil
}

// Package openvpn owns an unexposed OpenVPN client runtime and userspace packet adapter.
package openvpn

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"

	"github.com/hamedsanaei/openvpn-go/client"
)

var (
	errAlreadyRun = errors.New("OpenVPN runtime has already run")
	errDNSPolicy  = errors.New("OpenVPN DNS advertisement requires a resolver policy")
)

// Runtime owns one OpenVPN client and its authenticated generation stacks.
type Runtime struct {
	client  *client.Client
	adapter packetAdapter
	started atomic.Bool
}

// New validates the client configuration without opening transport sockets.
func New(config client.Config) (*Runtime, error) {
	if config.AdvertiseDNS {
		return nil, errDNSPolicy
	}
	return newManagedRuntime(config)
}

func newManagedRuntime(config client.Config) (*Runtime, error) {
	core, err := client.New(config)
	if err != nil {
		return nil, err
	}
	return &Runtime{client: core}, nil
}

// Run connects, serves authenticated generations until cancellation or failure,
// and closes all owned resources on return. A Runtime runs only once.
func (r *Runtime) Run(ctx context.Context) (err error) {
	if !r.started.CompareAndSwap(false, true) {
		return errAlreadyRun
	}
	defer func() { err = errors.Join(err, r.Close()) }()

	if err := r.client.Connect(ctx); err != nil {
		return err
	}
	var dnsErr error
	err = r.client.RunConfigured(ctx, &r.adapter, func(ctx context.Context, generation client.TunnelGeneration) (func(), error) {
		rollback, err := r.adapter.configure(ctx, generation)
		if errors.Is(err, errDNSPolicy) {
			dnsErr = err
		}
		return rollback, err
	})
	return errors.Join(err, dnsErr)
}

// DialContext opens a numeric TCP or UDP destination in the current tunnel.
func (r *Runtime) DialContext(ctx context.Context, network string, remote netip.AddrPort) (net.Conn, error) {
	return r.adapter.dialContext(ctx, network, remote)
}

// Close stops the client, joins forwarding, and releases the borrowed adapter.
func (r *Runtime) Close() error {
	return errors.Join(r.client.Close(), r.adapter.Close())
}

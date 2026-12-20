package openvpn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hamedsanaei/openvpn-go/client"
	"github.com/hamedsanaei/openvpn-go/transport"
)

type dialFunc func(context.Context, string, string) (transport.PacketConn, error)

func (f dialFunc) DialPacket(ctx context.Context, network, address string) (transport.PacketConn, error) {
	return f(ctx, network, address)
}

func newTestRuntime(t *testing.T, dialer dialFunc) *Runtime {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := New(client.Config{
		Endpoints: []client.Endpoint{{Host: "127.0.0.1"}},
		Dialer:    dialer,
		TLS: &client.TLSConfig{
			CA:                pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			AllowPasswordOnly: true,
		},
		Credentials: &client.Credentials{Username: "fixture", Password: "fixture-only"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime
}

func TestRuntimeCloseJoinsConnectWithoutStoppingAnotherRuntime(t *testing.T) {
	start := func() (*Runtime, context.CancelFunc, <-chan error, <-chan struct{}) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		entered := make(chan struct{})
		runtime := newTestRuntime(t, func(ctx context.Context, _, _ string) (transport.PacketConn, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		result := make(chan error, 1)
		go func() { result <- runtime.Run(ctx) }()
		return runtime, cancel, result, entered
	}
	first, _, resultFirst, enteredFirst := start()
	_, cancelSecond, resultSecond, enteredSecond := start()
	for _, entered := range []<-chan struct{}{enteredFirst, enteredSecond} {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("runtime did not reach its dialer")
		}
	}

	if _, err := first.DialContext(t.Context(), "udp", testPeer); !errors.Is(err, errNotReady) {
		t.Fatalf("egress before authentication: %v", err)
	}
	if err := first.Run(t.Context()); !errors.Is(err, errAlreadyRun) {
		t.Fatalf("concurrent Run error: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-resultFirst:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("closing the first runtime: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("first runtime did not stop")
	}
	select {
	case err := <-resultSecond:
		t.Fatalf("stopping one runtime ended the other: %v", err)
	default:
	}
	cancelSecond()
	select {
	case err := <-resultSecond:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceling the second runtime: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second runtime did not stop")
	}
}

func TestRuntimeReturnsRedactedConnectFailure(t *testing.T) {
	const private = "opaque transport dial detail"
	runtime := newTestRuntime(t, func(context.Context, string, string) (transport.PacketConn, error) {
		return nil, errors.New(private)
	})
	err := runtime.Run(t.Context())
	if failure, ok := errors.AsType[*client.Error](err); !ok || failure.Code != client.CodeNetwork {
		t.Fatalf("expected the library's network failure, got %v", err)
	}
	if strings.Contains(err.Error(), private) {
		t.Fatal("runtime exposed the raw transport failure")
	}
	if _, err := runtime.DialContext(t.Context(), "udp", testPeer); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("failed runtime did not close egress: %v", err)
	}
}

func TestRuntimeRejectsDNSAdvertisementWithoutAResolverPolicy(t *testing.T) {
	_, err := New(client.Config{
		Endpoints:    []client.Endpoint{{Host: "127.0.0.1"}},
		AdvertiseDNS: true,
	})
	if !errors.Is(err, errDNSPolicy) {
		t.Fatalf("unsupported DNS capability: %v", err)
	}
}

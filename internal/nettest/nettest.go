// Package nettest provides loopback fixtures for tests of network clients.
package nettest

import (
	"context"
	"net"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Port is a loopback TCP port that refuses connections until Listen is
// called. It is bound from the start, so no other process can take it in the
// meantime, which closing and later re-binding a listener cannot guarantee.
type Port struct {
	Endpoint string
}

// ReservePort holds a loopback port without listening on it.
//
// A connected socket holds the port. A socket that is only bound would refuse
// connections on Linux, but Darwin drops them and leaves the client to time
// out. A connected socket matches only its own peer, so both kernels refuse
// everyone else.
func ReservePort(t *testing.T) *Port {
	t.Helper()
	// The peer stays open with the reservation: closing it would reset the
	// connection that holds the port.
	peer, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	dialer := net.Dialer{
		LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)},
		Control:   sharePort,
	}
	held, err := dialer.Dial("tcp4", peer.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	return &Port{Endpoint: held.LocalAddr().String()}
}

// Listen starts accepting connections on the reserved port. It is safe to call
// from any goroutine; the caller closes the listener.
func (p *Port) Listen() (net.Listener, error) {
	config := net.ListenConfig{Control: sharePort}
	return config.Listen(context.Background(), "tcp4", p.Endpoint)
}

// sharePort lets Listen bind the port while the reservation still holds it.
// Both sockets must set the option, so an ordinary bind still fails.
func sharePort(_, _ string, conn syscall.RawConn) error {
	var optionErr error
	if err := conn.Control(func(fd uintptr) {
		optionErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	}); err != nil {
		return err
	}
	return optionErr
}

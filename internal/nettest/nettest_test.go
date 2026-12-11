package nettest

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

func TestReservedPortRefusesUntilListen(t *testing.T) {
	port := ReservePort(t)

	if conn, err := net.DialTimeout("tcp", port.Endpoint, 5*time.Second); !errors.Is(err, syscall.ECONNREFUSED) {
		if err == nil {
			conn.Close()
		}
		t.Fatalf("dial before Listen: error = %v, want connection refused", err)
	}
	if other, err := net.Listen("tcp", port.Endpoint); !errors.Is(err, syscall.EADDRINUSE) {
		if err == nil {
			other.Close()
		}
		t.Fatalf("another bind of the reserved port: error = %v, want address in use", err)
	}

	listener, err := port.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.DialTimeout("tcp", port.Endpoint, 5*time.Second)
	if err != nil {
		t.Fatalf("dial after Listen: %v", err)
	}
	conn.Close()
}

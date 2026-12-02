package transport

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

func TestDialContextPortRefused(t *testing.T) {
	// Reserve the destination port with a UDP socket that accepts datagrams
	// only from peer. Linux returns ICMP port unreachable to any other sender.
	// Keeping both sockets open prevents ephemeral port reuse during the test.
	peer := udpSocket(t)
	destination, err := net.DialUDP("udp4", nil, peer.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conn, err := DialContext(ctx, destination.LocalAddr().String(), "agent", DefaultConfig())
	if conn != nil {
		conn.Close()
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("expected a UDP port refusal before the opening deadline, got %v", err)
	}
}

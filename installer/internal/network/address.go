package network

import (
	"context"
	"net"
)

// DefaultIPv4 returns the local IPv4 address selected by the default route.
func DefaultIPv4(ctx context.Context) (string, error) {
	// Connecting a UDP socket selects a source address without sending a packet.
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "udp4", "1.1.1.1:53")
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()

	return conn.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

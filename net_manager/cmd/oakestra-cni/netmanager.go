// This file implements the plugin's HTTP client for NetManager's Unix socket.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const maxResponseBytes = 64 << 10 // 64 KiB

// post uses HTTP as a framing protocol on the local Unix socket.
func post(socket, path string, request, result any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	defer transport.CloseIdleConnections()
	client := http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Post("http://netmanager"+path, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("NetManager %s over %s: %w", path, socket, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if result == nil && resp.StatusCode == http.StatusNoContent {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read NetManager %s response: %w", path, err)
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("NetManager %s response is too large", path)
	}
	if result == nil || resp.StatusCode != http.StatusOK {
		return fmt.Errorf("NetManager %s: HTTP %s: %s", path, resp.Status, strings.TrimSpace(string(data)))
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("decode NetManager %s response: %w", path, err)
	}
	return nil
}

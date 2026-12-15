/*
Copyright The HAMi Authors.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

// A metrics listener that cannot bind must fail the process: before, the
// error only cancelled the context and main returned 0, so the pod completed.
func TestServeReturnsListenError(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()

	done := make(chan error, 1)
	go func() { done <- serve(context.Background(), &http.Server{Addr: busy.Addr().String()}) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("serve() = nil on a port in use, want the listen error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve() did not return on a port in use")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := serve(ctx, &http.Server{Addr: "127.0.0.1:0"}); err != nil {
		t.Errorf("serve() after cancel = %v, want nil", err)
	}
}

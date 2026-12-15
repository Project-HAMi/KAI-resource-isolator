/*
Copyright The HAMi Authors.
SPDX-License-Identifier: Apache-2.0
*/

package main

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

// A rollout must not lose admission requests: with failurePolicy Ignore each
// one admits a pod without a limit. After SIGTERM the webhook still has to
// take new connections for the drain period and finish a request in flight.
func TestServeDrainsOnShutdown(t *testing.T) {
	dir := t.TempDir()
	writeCert(t, dir, "webhook", time.Now())
	certs := &certReloader{certFile: filepath.Join(dir, "tls.crt"), keyFile: filepath.Join(dir, "tls.key")}

	started, release := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/fast", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/slow", func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second, TLSConfig: &tls.Config{GetCertificate: certs.get, MinVersion: tls.VersionTLS12}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) error {
		c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- self-signed test cert
		}}
		resp, err := c.Get("https://" + ln.Addr().String() + path)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}

	const drain = 500 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, srv, ln, drain) }()
	slow := make(chan error, 1)
	go func() { slow <- get("/slow") }()
	<-started

	cancel()
	time.Sleep(drain / 5)
	if err := get("/fast"); err != nil {
		t.Errorf("new connection during the drain: %v", err)
	}
	time.Sleep(drain)
	select {
	case err := <-served:
		t.Fatalf("serve returned %v with a request in flight", err)
	default:
	}
	close(release)
	if err := <-slow; err != nil {
		t.Errorf("request in flight: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("serve() = %v, want nil", err)
	}
	if err := get("/fast"); err == nil {
		t.Error("server still accepts connections after shutdown")
	}
}

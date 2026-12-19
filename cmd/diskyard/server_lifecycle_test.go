package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"diskyard/internal/driver"
)

func TestServerBindFailureDoesNotApplyShares(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	st := openTestStore(t, t.TempDir())
	defer st.Close()
	host := &shareRecorder{MockHost: driver.NewMock()}
	prepare := func(context.Context) error {
		t.Fatal("ran startup work before binding")
		return nil
	}
	settings := serveSettings{ListenAddr: occupied.Addr().String()}
	if err := runServer(t.Context(), st, host, settings, "mock", prepare); err == nil {
		t.Fatal("server started on a port already in use")
	}
	if _, applied, _ := host.state(); applied != 0 {
		t.Fatalf("failed startup still applied shares %d times", applied)
	}
}

func TestServeTLSWaitsForActiveRequestOnShutdown(t *testing.T) {
	cert, key := writeSelfSigned(t, t.TempDir(), "nas")
	config, err := serverTLS(serveSettings{TLSCert: cert, TLSKey: key}, "")
	if err != nil {
		t.Fatal(err)
	}
	// The server must use the pair it validated even if a renewal removes the files.
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(config.Certificates[0].Leaf)
	client := http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "nas"}},
		Timeout:   5 * time.Second,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, stopping, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	srv := &http.Server{TLSConfig: config, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopping)
		<-finish
		w.WriteHeader(http.StatusNoContent)
	})}
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, srv, ln, "mock") }()
	response := make(chan error, 1)
	go func() {
		resp, err := client.Get("https://" + ln.Addr().String())
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Errorf("status %d", resp.StatusCode)
			}
		}
		response <- err
	}()
	select {
	case <-started:
	case err := <-response:
		t.Fatalf("request ended before reaching handler: %v", err)
	}
	cancel()
	select {
	case <-stopping:
	case <-time.After(2 * time.Second):
		close(finish)
		t.Fatal("request context never canceled")
	}
	select {
	case err := <-done:
		close(finish)
		t.Fatalf("serve returned before handler cleanup: %v", err)
	default:
		close(finish)
	}
	if err := <-response; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

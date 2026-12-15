package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestShutdownDrainsActiveRequest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	entered, release, stopping := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
		}
	})}
	server.RegisterOnShutdown(func() { close(stopping) })
	a := App{httpServer: server, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- a.serve(ctx, listener) }()

	client := &http.Client{Timeout: 5 * time.Second}
	response := make(chan *http.Response, 1)
	failure := make(chan error, 1)
	go func() {
		r, err := client.Get("http://" + listener.Addr().String())
		if err != nil {
			failure <- err
			return
		}
		response <- r
	}()
	select {
	case <-entered:
	case err := <-failure:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach the handler")
	}
	cancel()
	select {
	case <-stopping:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not start")
	}
	close(release)
	select {
	case r := <-response:
		r.Body.Close()
		if r.StatusCode != http.StatusNoContent {
			t.Fatalf("active request returned status %d", r.StatusCode)
		}
	case err := <-failure:
		t.Fatalf("active request was interrupted: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("active request did not complete")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop after draining")
	}
}

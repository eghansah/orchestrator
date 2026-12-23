package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestSplitAddrs(t *testing.T) {
	got := splitAddrs(" 127.0.0.1:80, 10.0.0.1:80,,127.0.0.1:80 ")
	if want := []string{"127.0.0.1:80", "10.0.0.1:80"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := splitAddrs(""); got != nil {
		t.Fatalf("empty list: got %v", got)
	}
}

func TestHostHasAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:80": true,
		"0.0.0.0:80":   true,
		"[::1]:80":     true,
		// TEST-NET-3: no host has it.
		"203.0.113.7:80": false,
	} {
		if got := hostHasAddr(addr); got != want {
			t.Errorf("%s: got %v, want %v", addr, got, want)
		}
	}
}

// An address that cannot be bound yet is retried until it can be.
func TestListenAndServeRetries(t *testing.T) {
	old := listenRetryMax
	listenRetryMax = 10 * time.Millisecond
	defer func() { listenRetryMax = old }()

	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := taken.Addr().String()

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok") //nolint:errcheck
	})}
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go listenAndServe(ctx, addr, srv.Serve) //nolint:errcheck

	time.Sleep(30 * time.Millisecond)
	taken.Close()

	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for ctx.Err() == nil {
		if resp, err := client.Get("http://" + addr); err == nil {
			resp.Body.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("never served the address after it became free")
}

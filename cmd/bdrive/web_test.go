package main

import (
	"io"
	"net"
	"net/http"
	"testing"
)

func TestHubHTTPServerSupportsH2CAndHTTP1(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	hs := newHubHTTPServer(ln.Addr().String(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, r.Proto)
	}))
	defer hs.Close()
	go func() { _ = hs.Serve(ln) }()

	url := "http://" + ln.Addr().String() + "/ping"

	// Client configured strictly for unencrypted HTTP/2 (h2c).
	h2cProto := new(http.Protocols)
	h2cProto.SetUnencryptedHTTP2(true)
	h2cClient := &http.Client{
		Transport: &http.Transport{
			Protocols: h2cProto,
		},
	}
	resp, err := h2cClient.Get(url)
	if err != nil {
		t.Fatalf("h2c GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Fatalf("h2c response = status %d proto %s (body %q), want 200 HTTP/2", resp.StatusCode, resp.Proto, body)
	}

	// Standard HTTP/1.1 client must continue working on the same listener.
	h1Proto := new(http.Protocols)
	h1Proto.SetHTTP1(true)
	h1Client := &http.Client{
		Transport: &http.Transport{
			Protocols: h1Proto,
		},
	}
	resp1, err := h1Client.Get(url)
	if err != nil {
		t.Fatalf("http/1.1 GET failed: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || resp1.ProtoMajor != 1 {
		t.Fatalf("http/1.1 response = status %d proto %s (body %q), want 200 HTTP/1.1", resp1.StatusCode, resp1.Proto, body1)
	}
}

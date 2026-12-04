package daemon

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ekilie/ekilied/internals/config"
)

// Regression test for ekilie/ekilied#24: an oversized WebSocket frame must be
// rejected by the read limit instead of being buffered without bound.
func TestOversizeWSFrameClosesConnection(t *testing.T) {
	oldLimit := wsReadLimit
	wsReadLimit = 1024
	t.Cleanup(func() { wsReadLimit = oldLimit })

	payload := bytes.Repeat([]byte("a"), int(wsReadLimit)+1024)
	srv := newWSTestServer(t, func(conn *websocket.Conn, n int) {
		_ = conn.Write(context.Background(), websocket.MessageText, payload)
		time.Sleep(100 * time.Millisecond)
	})

	cfg := &config.Config{WsURL: wsURL(srv), SessionToken: "test"}
	c := NewWSClient(cfg, context.Background(), nil)

	done := make(chan error, 1)
	go func() { done <- c.connectOnce(context.Background()) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("connectOnce = nil, want an oversize message error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("oversize frame did not close the connection")
	}
	if c.getConn() != nil {
		t.Fatal("connection still set after an oversize frame")
	}
}

// Regression test for ekilie/ekilied#24: a blocked write must surface within
// the write timeout and end the connection so the reconnect loop takes over.
func TestBlockedWSWriteTimesOut(t *testing.T) {
	oldTimeout := wsWriteTimeout
	wsWriteTimeout = 200 * time.Millisecond
	t.Cleanup(func() { wsWriteTimeout = oldTimeout })

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	srv := newWSTestServer(t, func(conn *websocket.Conn, n int) {
		// Accept the connection but never read, so client writes block once
		// the socket buffers fill.
		<-release
	})

	cfg := &config.Config{WsURL: wsURL(srv), SessionToken: "test"}
	c := NewWSClient(cfg, context.Background(), nil)

	done := make(chan error, 1)
	go func() { done <- c.connectOnce(context.Background()) }()

	deadline := time.Now().Add(3 * time.Second)
	for c.getConn() == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if c.getConn() == nil {
		t.Fatal("connection was never established")
	}

	msg := bytes.Repeat([]byte("x"), 1<<20)
	sendDeadline := time.After(2 * time.Second)
sendLoop:
	for {
		select {
		case c.egress <- msg:
		case <-sendDeadline:
			break sendLoop
		}
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("connectOnce = nil, want a write timeout error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked write did not time out")
	}
}

func TestDecodeLimitedJSONRejectsOversizeBody(t *testing.T) {
	oldLimit := maxHTTPResponseBytes
	maxHTTPResponseBytes = 64
	t.Cleanup(func() { maxHTTPResponseBytes = oldLimit })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"padding":"`+strings.Repeat("a", 256)+`"}`)
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var body map[string]any
	err = decodeLimitedJSON(resp, &body)
	if err == nil {
		t.Fatal("decodeLimitedJSON = nil, want an oversize error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error = %v, want an exceeds message", err)
	}
}

func TestDecodeLimitedJSONAcceptsSmallBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"success":true,"data":{"id":7}}`)
	}))
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()

	var body struct {
		Success bool `json:"success"`
		Data    struct {
			ID uint `json:"id"`
		} `json:"data"`
	}
	if err := decodeLimitedJSON(resp, &body); err != nil {
		t.Fatalf("decodeLimitedJSON: %v", err)
	}
	if !body.Success || body.Data.ID != 7 {
		t.Fatalf("decoded body = %+v", body)
	}
}

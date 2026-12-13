package executor

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/common"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexChatCacheKeyOnWebsocket(t *testing.T) {
	req := cliproxyexecutor.Request{Payload: []byte(`{"prompt_cache_key":" key1 "}`)}
	body, headers, err := applyCodexPromptCacheHeadersWithContext(t.Context(), sdktranslator.FormatOpenAI, req, []byte(`{"input":[]}`))
	if err != nil || gjson.GetBytes(body, "prompt_cache_key").String() != "key1" || headers.Get("Conversation_id") != "key1" {
		t.Fatalf("missing explicit Chat cache key: %s %v %v", body, headers, err)
	}
}

func TestCodexSOCKSHandshakeCancellation(t *testing.T) {
	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			dialer := newProxyAwareWebsocketDialer(nil, &cliproxyauth.Auth{ProxyURL: scheme + "://" + ln.Addr().String()})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				conn, err := dialer.NetDialContext(ctx, "tcp", "example.invalid:443")
				if conn != nil {
					_ = conn.Close()
				}
				done <- err
			}()
			_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
			peer, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			_ = peer.SetReadDeadline(time.Now().Add(3 * time.Second))
			var hello [3]byte
			if _, err := io.ReadFull(peer, hello[:]); err != nil || hello[0] != 5 {
				t.Fatalf("SOCKS greeting: %v %v", hello, err)
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("unexpected dial error: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("SOCKS handshake outlived cancellation")
			}
			if _, err := peer.Read(hello[:]); !errors.Is(err, io.EOF) {
				t.Errorf("proxy socket left open: %v", err)
			}
		})
	}
}

func TestCodexTransportRejectsVideoBeforeDispatch(t *testing.T) {
	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	payload := []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"Describe the video."},{"type":"video_url","video_url":{"url":"data:video/mp4;base64,AAAAIGZ0eXBtcDQy"}}]}]}`)
	auth := &cliproxyauth.Auth{
		Provider: "codex",
		Attributes: map[string]string{
			"api_key":   "k",
			"base_url":  server.URL,
			"plan_type": "pro",
		},
	}
	executors := []struct {
		name string
		exec cliproxyauth.ProviderExecutor
	}{
		{name: "codex http", exec: NewCodexExecutor(&config.Config{})},
		{name: "codex websockets", exec: NewCodexWebsocketsExecutor(&config.Config{})},
	}
	req := cliproxyexecutor.Request{Model: "m", Payload: payload}
	for _, target := range executors {
		opts := func(stream bool) cliproxyexecutor.Options {
			return cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI, Stream: stream}
		}
		calls := map[string]func() error{
			"Execute": func() error {
				_, errExec := target.exec.Execute(context.Background(), auth, req, opts(false))
				return errExec
			},
			"ExecuteStream": func() error {
				_, errStream := target.exec.ExecuteStream(context.Background(), auth, req, opts(true))
				return errStream
			},
			"CountTokens": func() error {
				_, errCount := target.exec.CountTokens(context.Background(), auth, req, opts(false))
				return errCount
			},
		}
		for method, call := range calls {
			errCall := call()
			var part *translatorcommon.UnsupportedPartError
			if !errors.As(errCall, &part) || part.Type != "video_url" || part.StatusCode() != http.StatusBadRequest {
				t.Errorf("%s %s: err = %v, want 400 unsupported video_url", target.name, method, errCall)
			}
		}
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream was called %d times, want 0", upstreamCalls.Load())
	}
}

func TestCodexWebsocketRequestCancellation(t *testing.T) {
	for _, ephemeral := range []bool{true, false} {
		peer := make(chan error, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				peer <- err
				return
			}
			defer conn.Close()
			_, _, err = conn.ReadMessage()
			peer <- err
		}))
		conn, _, err := websocket.DefaultDialer.Dial("ws"+server.URL[4:], nil)
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		closer := newWebsocketConnectionCloser(conn)
		ctx, cancel := context.WithCancel(t.Context())
		testWebsocketWritePayloadHook = func(*websocket.Conn) {
			cancel()
			if ephemeral {
				select {
				case err := <-peer:
					if err == nil {
						t.Error("canceled ephemeral write reached upstream")
					}
				case <-time.After(2 * time.Second):
					t.Error("ephemeral upload was not interrupted")
				}
			}
		}
		err = writeCodexWebsocketRequest(ctx, newEphemeralCodexWebsocketSession(), conn, closer, []byte("{}"), ephemeral)
		testWebsocketWritePayloadHook = nil
		cancel()
		if ephemeral && !errors.Is(err, context.Canceled) {
			t.Errorf("upload: %v", err)
		}
		if !ephemeral && err != nil {
			t.Errorf("cancellation closed a reusable socket: %v", err)
		}
		_ = closer.Close()
		server.Close()
	}
}

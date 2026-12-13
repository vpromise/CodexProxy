package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestCodexWebsocketContinuationUsageEffort(t *testing.T) {
	const high = `{"type":"configuration_update","reasoning":{"effort":"high"}},`
	const low = `{"type":"configuration_update","reasoning":{"effort":"low"}},`
	const formatOnly = `{"type":"configuration_update","text":{"format":{"type":"text"}}},`
	type turnCase struct{ parent, baseline, update, want string }
	turns := []turnCase{
		{"", "xhigh", "", "xhigh"},
		{"r0", "xhigh", high, "high"},
		{"r1", "xhigh", "", "high"},
		{"r2", "xhigh", low, "low"},
		{"r3", "xhigh", "", "low"},
		{"r4", "xhigh", high, "high"},
		{"r4", "xhigh", formatOnly, "low"},
		{"r6", "xhigh", "", "low"},
		{"r0", "medium", "", "medium"},
		{"r5", "xhigh", "", "high"},
		{"", "xhigh", "", "xhigh"},
		{"missing", "medium", "", "medium"},
	}
	for _, mode := range []string{"stream", "buffered", "execute", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer func() {
					if errClose := conn.Close(); errClose != nil {
						t.Error(errClose)
					}
				}()
				for i, turn := range turns {
					_, body, errRead := conn.ReadMessage()
					if errRead != nil {
						t.Error(errRead)
						return
					}
					first := gjson.GetBytes(body, "input.0")
					var update string
					if first.Get("type").String() == "configuration_update" {
						update = first.Raw + ","
					}
					if gjson.GetBytes(body, "reasoning.effort").String() != turn.baseline ||
						gjson.GetBytes(body, "previous_response_id").String() != turn.parent || update != turn.update {
						t.Errorf("r%d: unexpected upstream request: %s", i, body)
					}
					for _, event := range []string{"response.created", "response.completed"} {
						frame := fmt.Sprintf(`{"type":%q,"response":{"id":"r%d","reasoning":{"effort":%q},"output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, event, i, turn.baseline)
						if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(frame)); errWrite != nil {
							t.Error(errWrite)
							return
						}
					}
				}
				_, _, _ = conn.ReadMessage()
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx = usage.WithRequestedModelAlias(core.WithDownstreamWebsocket(ctx), t.Name())
			capture := &compatStreamAccountingCapture{alias: t.Name(), records: make(chan usage.Record, 1)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			exec := NewCodexWebsocketsExecutor(&config.Config{Codex: config.CodexConfig{StreamBootstrapBuffering: mode == "buffered"}})
			exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
			defer exec.CloseExecutionSession(t.Name())
			auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "codex", Attributes: map[string]string{"base_url": server.URL, "websockets": "true"}, Metadata: map[string]any{"access_token": "test"}}
			opts := core.Options{SourceFormat: sdktranslator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: t.Name()}}
			for i, turn := range turns {
				parent := ""
				if turn.parent != "" {
					parent = fmt.Sprintf(`"previous_response_id":%q,`, turn.parent)
				}
				body := fmt.Sprintf(`{"type":"response.create","model":"gpt-6-astra",%s"reasoning":{"effort":%q},"input":[%s{"role":"user","content":"turn %d"}]}`, parent, turn.baseline, turn.update, i)
				req := core.Request{Model: "gpt-6-astra", Payload: []byte(body)}
				if mode == "execute" || (mode == "mixed" && i%2 == 0) {
					if _, errExecute := exec.Execute(ctx, auth, req, opts); errExecute != nil {
						t.Fatal(errExecute)
					}
				} else {
					result, err := exec.ExecuteStream(ctx, auth, req, opts)
					if err != nil {
						t.Fatal(err)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatal(chunk.Err)
						}

					}
				}
				select {
				case record := <-capture.records:
					if got := record.ReasoningEffort; got != turn.want {
						t.Errorf("r%d usage effort = %q, want %q", i, got, turn.want)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			// Force a terminal write failure after selecting the original connection.
			testWebsocketWritePayloadHook = func(conn *websocket.Conn) {
				if errClose := conn.Close(); errClose != nil {
					t.Error(errClose)
				}
			}
			defer func() { testWebsocketWritePayloadHook = nil }()
			ctx = core.WithRequiredUpstreamWebsocket(ctx)
			req := core.Request{Model: "gpt-6-astra", Payload: []byte(`{"model":"gpt-6-astra","previous_response_id":"r5","reasoning":{"effort":"xhigh"},"input":[]}`)}
			var errWrite error
			if mode == "execute" {
				_, errWrite = exec.Execute(ctx, auth, req, opts)
			} else {
				_, errWrite = exec.ExecuteStream(ctx, auth, req, opts)
			}
			if errWrite == nil {
				t.Fatal("expected a write error")
			}

			select {
			case record := <-capture.records:
				if !record.Failed || record.ReasoningEffort != "high" {
					t.Errorf("write failure: failed=%t effort=%q, want true, high", record.Failed, record.ReasoningEffort)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestCodexWebsocketEffortConnectionBoundary(t *testing.T) {
	first, retry := &websocket.Conn{}, &websocket.Conn{}
	sess := &codexWebsocketSession{}
	sess.resetTerminalError(first)
	frame := []byte(`{"response":{"id":"r1"}}`)
	body := []byte(`{"previous_response_id":"r1"}`)
	sess.rememberEffort(first, frame, "high")
	if _, ok := sess.terminalResponseIDs["r1"]; ok {
		t.Fatal("usage reporting marked a response terminal")
	}
	sess.terminalResponseIDs["r1"] = ""
	sess.rememberEffort(first, frame, "high")
	if sess.parentEffort(first, body) != "high" || sess.parentEffort(retry, body) != "" {
		t.Fatal("effort escaped its original connection")
	}
	sess.resetTerminalError(retry)
	sess.terminalResponseIDs["r1"] = ""
	sess.rememberEffort(first, frame, "high")
	if sess.parentEffort(retry, body) != "" {
		t.Fatal("late frame overwrote a new connection")
	}
}

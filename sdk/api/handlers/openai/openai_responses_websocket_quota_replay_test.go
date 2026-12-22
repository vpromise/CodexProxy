package openai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
)

type quotaUsageSink struct {
	model   string
	records chan usage.Record
}

func (s quotaUsageSink) HandleUsage(_ context.Context, r usage.Record) {
	if s.records != nil && r.Model == s.model {
		select {
		case s.records <- r:
		default:
		}
	}
}

// Exercise the real upstream reader and disconnect subscriber. A pinned turn
// must finish accounting before the client can reconnect for its full replay.
func TestResponsesWebsocketQuotaReplay(t *testing.T) {
	for _, tc := range []struct {
		name, frame                       string
		account, buffer, closeImmediately bool
	}{
		{"account_type", `{"type":"error","status":429,"body":{"error":{"type":"usage_limit_reached","resets_in_seconds":120}}}`, true, true, true},
		{"model_code", `{"type":"error","status":429,"error":{"code":"model_cooldown","reset_seconds":120}}`, false, false, false},
		{"account_code", `{"type":"error","status":429,"error":{"code":"usage_limit_reached","resets_in_seconds":120}}`, true, false, false},
		{"account_failed_eof", `{"type":"response.failed","response":{"id":"r2","error":{"code":"usage_limit_reached","resets_in_seconds":120}}}`, true, false, true},
		{"model_failed", `{"type":"response.failed","response":{"id":"r2","error":{"type":"model_cooldown","retry_after_ms":120000}}}`, false, true, false},
		{"model_error_eof", `{"type":"error","error":{"code":"model_cooldown"},"headers":{"Retry-After":"120"}}`, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := "quota-replay-" + tc.name
			aID, bID := model+"-a", model+"-b"
			sink := quotaUsageSink{model: model, records: make(chan usage.Record, 8)}
			usage.RegisterNamedPlugin("quota-replay-test", sink)
			t.Cleanup(func() { usage.RegisterNamedPlugin("quota-replay-test", quotaUsageSink{}) })

			var mu sync.Mutex
			var attempts []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				for {
					_, payload, err := c.ReadMessage()
					if err != nil {
						return
					}
					mu.Lock()
					attempts = append(attempts, key)
					n := len(attempts)
					mu.Unlock()
					if n == 2 {
						if gjson.GetBytes(payload, "previous_response_id").String() != "r1" {
							t.Error("missing continuation")
						}
						if err = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"r2"}}`)); err != nil {
							t.Error(err)
							return
						}
						if err = c.WriteMessage(websocket.TextMessage, []byte(tc.frame)); err != nil {
							t.Error(err)
							return
						}
						if tc.closeImmediately {
							return
						}
						continue
					}
					if n == 3 && (gjson.GetBytes(payload, "previous_response_id").Exists() || len(gjson.GetBytes(payload, "input").Array()) != 2) {
						t.Error("backup did not receive full replay")
					}
					completed := fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, n)
					if err = c.WriteMessage(websocket.TextMessage, []byte(completed)); err != nil {
						t.Error(err)
						return
					}
				}
			}))
			defer upstream.Close()

			cfg := &config.Config{}
			cfg.Codex.StreamBootstrapBuffering = tc.buffer
			manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
			reg := registry.GetGlobalRegistry()
			for _, id := range []string{aID, bID} {
				reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}, {ID: model + "-sibling"}})
				t.Cleanup(func() { reg.UnregisterClient(id) })
				_, err := manager.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{"base_url": upstream.URL, "api_key": id, "websockets": "true"}})
				if err != nil {
					t.Fatal(err)
				}
			}

			h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
			router := gin.New()
			router.GET("/v1/responses", h.ResponsesWebsocket)
			downstream := httptest.NewServer(router)
			defer downstream.Close()

			dial := func() *websocket.Conn {
				t.Helper()
				c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close() })
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				return c
			}
			send := func(c *websocket.Conn, body string) {
				t.Helper()
				if err := c.WriteMessage(websocket.TextMessage, []byte(body)); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(c *websocket.Conn, kind string) {
				t.Helper()
				_, b, err := c.ReadMessage()
				if err != nil || gjson.GetBytes(b, "type").String() != kind {
					t.Fatalf("want %s, got %s (%v)", kind, b, err)
				}
			}

			c := dial()
			send(c, fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"m1"}]}`, model))
			expect(c, "response.completed")
			before := time.Now()
			send(c, `{"type":"response.create","previous_response_id":"r1","input":[{"type":"message","id":"m2"}]}`)
			if !tc.buffer {
				expect(c, "response.created")
			}
			_, body, err := c.ReadMessage()
			if tc.buffer && err == nil && gjson.GetBytes(body, "type").String() == "response.created" {
				_, body, err = c.ReadMessage()
			}
			var closed *websocket.CloseError
			if !errors.As(err, &closed) || closed.Code != websocket.CloseServiceRestart || closed.Text != wsHTTPReplayRequiredCloseReason {
				t.Fatalf("want 1012 replay, got %s (%v)", body, err)
			}

			a, _ := manager.GetByID(aID)
			state := a.ModelStates[model]
			if a.Failed != 1 || state == nil || state.LastError == nil || state.LastError.HTTPStatus != 429 || state.NextRetryAfter.Before(before.Add(120*time.Second)) || (a.Quota.Reason == "credential_quota") != tc.account {
				t.Fatalf("incorrect cooling at close: failures=%d account=%v model=%+v", a.Failed, a.Quota, state)
			}
			if tc.account && a.Quota.NextRecoverAt.Before(before.Add(120*time.Second)) {
				t.Fatal("credential reset lost")
			}
			mu.Lock()
			n := len(attempts)
			mu.Unlock()
			if n != 2 {
				t.Fatalf("upstream attempts before client replay = %d", n)
			}

			backup := dial()
			send(backup, fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"m1"},{"type":"message","id":"m2"}]}`, model))
			expect(backup, "response.completed")
			mu.Lock()
			got := strings.Join(attempts, ",")
			mu.Unlock()
			if got != aID+","+aID+","+bID {
				t.Fatalf("unexpected attempts: %s", got)
			}

			// Check that a different model remains usable on the same account
			// after a model-only cooldown.
			sibling := dial()
			send(sibling, fmt.Sprintf(`{"type":"response.create","model":%q,"input":[{"type":"message","id":"m3"}]}`, model+"-sibling"))
			expect(sibling, "response.completed")
			wantSibling := aID
			if tc.account {
				wantSibling = bID
			}
			mu.Lock()
			got = strings.Join(attempts, ",")
			mu.Unlock()
			if got != strings.Join([]string{aID, aID, bID, wantSibling}, ",") {
				t.Fatalf("incorrect sibling routing: %s", got)
			}

			// A queue marker lets us count records without timing sleeps.
			usage.PublishRecord(t.Context(), usage.Record{Model: model, AuthID: "marker"})
			var records []usage.Record
			for {
				select {
				case record := <-sink.records:
					if record.AuthID == "marker" {
						if len(records) != 3 || records[0].Failed || !records[1].Failed || records[1].Fail.StatusCode != 429 || records[2].Failed || records[2].AuthID != bID {
							t.Fatalf("incorrect usage sequence (%d records)", len(records))
						}
						return
					}
					records = append(records, record)
				case <-time.After(5 * time.Second):
					t.Fatal("missing usage queue marker")
				}
			}
		})
	}
}

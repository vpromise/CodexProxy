package executor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestCodexRemovalKeepsOtherActiveWebsocket(t *testing.T) {
	m := coreauth.NewManager(nil, nil, nil)
	e := NewCodexAutoExecutor(nil)
	e.wsExec.store = &codexWebsocketSessionStore{}
	m.RegisterExecutor(e)
	accepted := make(chan *websocket.Conn, 2)
	u := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- c
	}))
	defer server.Close()
	peers := map[string]*websocket.Conn{}
	sessions := map[string]*codexWebsocketSession{}
	for _, id := range []string{"removed", "retained"} {
		_, err := m.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive})
		if err != nil {
			t.Fatal(err)
		}
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		peer := <-accepted
		peers[id] = peer
		defer peer.Close()
		s := e.wsExec.getOrCreateSession("session-" + id)
		s.authID = id
		s.conn = c
		s.connCloser = newWebsocketConnectionCloser(c)
		sessions[id] = s
		if err = c.WriteMessage(websocket.TextMessage, []byte("before")); err != nil {
			t.Fatal(err)
		}
		if _, _, err = peer.ReadMessage(); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.RemoveWithPersistence(t.Context(), "removed", nil); err != nil {
		t.Fatal(err)
	}
	if s := e.wsExec.getOrCreateSession("session-retained"); s != sessions["retained"] || s.conn == nil {
		t.Fatal("unrelated account lost its session")
	}
	if err := sessions["retained"].conn.WriteMessage(websocket.TextMessage, []byte("after")); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := peers["retained"].ReadMessage(); err != nil || string(msg) != "after" {
		t.Fatalf("unrelated stream lost: %v", err)
	}
	if err := peers["removed"].SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_, _, err := peers["removed"].ReadMessage()
	var ne net.Error
	if err == nil || errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("removed peer still active: %v", err)
	}
	if _, err := m.Register(t.Context(), &coreauth.Auth{ID: "removed", Provider: "codex", Status: coreauth.StatusActive}); err != nil {
		t.Fatal(err)
	}
	if s := e.wsExec.getOrCreateSession("session-removed"); s == sessions["removed"] {
		t.Fatal("reused removed session")
	}
	m.RegisterExecutor(NewCodexAutoExecutor(nil))
	if sessions["retained"].conn != nil {
		t.Fatal("executor replacement no longer closes sessions")
	}
}

func TestCodexRemovalDuringDial(t *testing.T) {
	for _, tc := range []struct {
		name, remove string
		reject       bool
	}{
		{"old", "old", false}, {"new", "new", false}, {"removed during rejected handshake", "new", true}, {"unrelated removal preserves rejection", "old", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := coreauth.NewManager(nil, nil, nil)
			e := NewCodexAutoExecutor(nil)
			e.wsExec.store = &codexWebsocketSessionStore{}
			m.RegisterExecutor(e)
			defer e.CloseExecutionSession(coreauth.CloseAllExecutionSessionsID)
			for _, id := range []string{"old", "new"} {
				if _, err := m.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive}); err != nil {
					t.Fatal(err)
				}
			}
			s := e.wsExec.getOrCreateSession("session")
			s.authID = "old"
			u := websocket.Upgrader{}
			done := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				m.Remove(r.Context(), tc.remove)
				if tc.reject {
					w.WriteHeader(http.StatusUpgradeRequired)
					return
				}
				c, err := u.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				<-done
			}))
			defer server.Close()
			defer close(done)
			conn, closer, resp, err := e.wsExec.ensureUpstreamConn(t.Context(), &coreauth.Auth{ID: "new", Provider: "codex"}, s, "new", "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if closer != nil {
				defer closer.Close()
			}
			if resp != nil {
				defer closeHTTPResponseBody(resp, "test handshake")
			}
			if tc.remove == "new" {
				if resp != nil {
					t.Fatalf("removed account leaked handshake status %d", resp.StatusCode)
				}
				if conn != nil || !errors.Is(err, context.Canceled) {
					t.Fatalf("removed account completed dial: %v", err)
				}
			} else if tc.reject {
				if err == nil || resp == nil || resp.StatusCode != http.StatusUpgradeRequired {
					t.Fatalf("lost genuine handshake rejection: %v", err)
				}
			} else if err != nil || conn == nil || e.wsExec.getOrCreateSession("session") != s {
				t.Fatalf("new account lost during old removal: %v", err)
			}
		})
	}
}

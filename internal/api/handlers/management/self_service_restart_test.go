package management

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	oauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestSelfServiceExplicitRestart(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			h := intakeTestHandler(t)
			token, r, dir := intakeInvite(t, h, provider)
			first := intakeStart(t, h, token, r, dir)
			restart := func(r *selfServiceRecord, status int) string {
				fields := gin.H{}
				selfServiceFlowInfo(fields, r)
				body, _ := json.Marshal(gin.H{"consent": true, "restart_state_sha256": fields["state_sha256"]})
				resp := intakeRequest(t, h.StartSelfServiceOAuth, token, string(body), "")
				if resp.Code != status {
					t.Fatalf("restart status %d, expected %d", resp.Code, status)
				}
				var data struct {
					URL string `json:"url"`
				}
				if err := json.Unmarshal(resp.Body.Bytes(), &data); err != nil {
					t.Fatal(err)
				}
				return data.URL
			}
			if resp := intakeRequest(t, h.StartSelfServiceOAuth, token, `{"consent":true,"restart_state_sha256":"broken"}`, ""); resp.Code != 400 {
				t.Fatal("malformed restart accepted")
			}
			url := restart(first, 200)
			next := intakeStart(t, h, token, r, dir)
			if url == first.AuthURL || url != next.AuthURL || next.Verifier == first.Verifier || next.State == first.State || !next.ExpiresAt.Equal(r.ExpiresAt) {
				t.Fatal("invalid early rotation")
			}
			if restart(first, 200) != url || restart(next, 409) != "" {
				t.Fatal("duplicate restart rotated the active link")
			}
			if resp := intakeRequest(t, h.CompleteSelfServiceOAuth, token, intakeCompleteBody(first), ""); resp.Code != 400 {
				t.Fatal("old callback accepted")
			}
			h.selfServiceExchange = func(context.Context, *config.Config, *selfServiceRecord, string) (map[string]any, error) {
				return nil, oauth.ErrInvalidGrant
			}
			resp := intakeRequest(t, h.CompleteSelfServiceOAuth, token, intakeCompleteBody(next), "")
			if resp.Code != 409 || !strings.Contains(resp.Body.String(), "grant_rejected") {
				t.Fatal("invalid grant did not prompt for new code")
			}
			saved, err := selfServiceRead(dir, r.ID)
			if err != nil || saved.AuthURL != "" || saved.Verifier != "" || saved.State != "" || saved.Credentials != nil {
				t.Fatal("rejected grant retained")
			}
			session := intakeRequest(t, h.GetSelfServiceOAuth, token, "{}", "")
			if !strings.Contains(session.Body.String(), "grant_rejected") || strings.Contains(session.Body.String(), "state_sha256") {
				t.Fatal("lost rejection after reload")
			}
			fresh := intakeStart(t, h, token, r, dir)
			if fresh.State == next.State || fresh.GrantRejected {
				t.Fatal("stale rejection")
			}
			h.selfServiceExchange = intakeMockExchange
			if resp := intakeRequest(t, h.CompleteSelfServiceOAuth, token, intakeCompleteBody(fresh), ""); resp.Code != 200 {
				t.Fatalf("new code failed %d", resp.Code)
			}
			restart(fresh, 409)
		})
	}
}

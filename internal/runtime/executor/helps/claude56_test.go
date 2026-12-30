package helps

import "testing"

func TestClaude56BetaFeatures(t *testing.T) {
	for _, id := range []string{"anthropic/claude-sonnet-5-6", "claude-opus-5-6"} {
		f := DetectClaudeBetaFeatures([]byte(`{"model":"` + id + `","output_config":{"timing":{}}}`))
		if !f.PerTurnControl || !f.MidConversationTools || !f.Timing || !f.ClearAt {
			t.Fatalf("%s: %+v", id, f)
		}
	}
}

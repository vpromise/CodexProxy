package translator

import (
	"context"
	"testing"
	"time"
)

func TestTokenCountCallbackCanReplaceItself(t *testing.T) {
	r := NewRegistry()
	r.Register("caller", "upstream", nil, ResponseTransform{TokenCount: func(context.Context, int64) []byte {
		r.Register("caller", "upstream", nil, ResponseTransform{TokenCount: func(context.Context, int64) []byte { return []byte("next") }})
		return []byte("initial")
	}})
	done := make(chan string, 1)
	invoke := func() string {
		return string(r.TranslateTokenCount(context.Background(), "upstream", "caller", 1, nil))
	}
	go func() { done <- invoke() }()
	select {
	case value := <-done:
		if value != "initial" || invoke() != "next" {
			t.Fatal("callback replacement did not respect the in-flight snapshot")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("token count callback blocked on registration")
	}
}

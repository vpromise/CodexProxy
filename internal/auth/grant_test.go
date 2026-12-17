package auth

import (
	"errors"
	"testing"
)

func TestCodeExchangeError(t *testing.T) {
	for _, tc := range []struct {
		code     int
		body     string
		rejected bool
	}{
		{400, `{"error":"invalid_grant"}`, true},
		{401, `{"error":{"code":"invalid_grant"}}`, true},
		{500, `{"error":"invalid_grant"}`, false},
		{429, `{"error":"invalid_grant"}`, false},
		{400, `{"error":"invalid_request","message":"invalid_grant"}`, false},
		{400, `invalid_grant`, false},
	} {
		if err := CodeExchangeError(tc.code, []byte(tc.body)); errors.Is(err, ErrInvalidGrant) != tc.rejected {
			t.Errorf("unexpected result for %d %s", tc.code, tc.body)
		}
	}
}

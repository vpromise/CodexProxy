package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// ErrInvalidGrant is only used for a definitive rejection of an authorization
// code. Transport errors or an ambiguous exchange must never enable a retry.
var ErrInvalidGrant = errors.New("OAuth authorization code rejected")

func CodeExchangeError(status int, body []byte) error {
	if status == http.StatusBadRequest || status == http.StatusUnauthorized {
		var response struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &response) == nil {
			var code string
			var nested struct {
				Code string `json:"code"`
			}
			if (json.Unmarshal(response.Error, &code) == nil && code == "invalid_grant") ||
				(json.Unmarshal(response.Error, &nested) == nil && nested.Code == "invalid_grant") {
				return ErrInvalidGrant
			}
		}
	}
	return fmt.Errorf("token exchange failed with status %d: %s", status, body)
}

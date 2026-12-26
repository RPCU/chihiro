package auth

import (
	"encoding/json"
	"strings"
	"testing"
)

// The token must never reach the browser: /api/user serializes UserInfo.
func TestUserInfoNeverSerializesTheToken(t *testing.T) {
	raw, err := json.Marshal(&UserInfo{Username: "u", IDToken: "SECRET"})
	if err != nil || strings.Contains(string(raw), "SECRET") {
		t.Fatalf("%s %v", raw, err)
	}
}

package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

func TestFillProfile(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/userinfo" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": server.URL, "authorization_endpoint": server.URL + "/a", "token_endpoint": server.URL + "/t",
				"jwks_uri": server.URL + "/k", "userinfo_endpoint": server.URL + "/userinfo",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sub": "me", "name": "Me", "preferred_username": "me-login", "email": "me@example.org", "groups": []string{"admin"},
		})
	}))
	defer server.Close()
	provider, err := oidc.NewProvider(context.Background(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	p := &OIDCProvider{provider: provider}
	token := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "x"})

	user := &UserInfo{Sub: "me", Groups: []string{"viewer"}}
	p.fillProfile(context.Background(), user, token)
	want := &UserInfo{Sub: "me", Name: "Me", Username: "me-login", Email: "me@example.org", Groups: []string{"viewer"}}
	if !reflect.DeepEqual(user, want) {
		t.Fatalf("%+v", user)
	}

	other := &UserInfo{Sub: "someone-else"}
	p.fillProfile(context.Background(), other, token)
	if other.Username != "" || other.Name != "" {
		t.Fatalf("took another user's profile: %+v", other)
	}
}

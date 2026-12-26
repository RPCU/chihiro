package cluster

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/Bealvio/chihiro/internal/auth"
)

// Kubernetes must see the user, never Chihiro, when something changes.
func TestChangesAreMadeAsTheUser(t *testing.T) {
	var seen []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))
	}))
	defer api.Close()

	config := &rest.Config{Host: api.URL, BearerToken: "chihiro"}
	manager := NewManager(
		dynamic.NewForConfigOrDie(config),
		schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta2", Resource: "clusters"},
		config,
		false,
	)
	as := func(user *auth.UserInfo) context.Context {
		return context.WithValue(context.Background(), auth.UserContextKey, user)
	}

	for name, ctx := range map[string]context.Context{"nobody": context.Background(), "no token": as(&auth.UserInfo{Username: "u"})} {
		if err := manager.DeleteCluster(ctx, "c", "n"); !errors.Is(err, ErrSignInAgain) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if len(seen) != 0 {
		t.Fatalf("reached Kubernetes without a user: %v", seen)
	}
	if err := manager.DeleteCluster(as(&auth.UserInfo{IDToken: "user"}), "c", "n"); !apierrors.IsForbidden(err) {
		t.Errorf("a refusal must stay recognizable: %v", err)
	}
	if len(seen) != 1 || seen[0] != "DELETE Bearer user" {
		t.Errorf("got %v", seen)
	}
}

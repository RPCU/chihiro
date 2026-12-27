package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Bealvio/chihiro/internal/auth"
	"github.com/Bealvio/chihiro/internal/watcher"
	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
)

// TestReadOnlyClusterBlocksMutation verifies that a cluster with ReadOnly=true
// is rejected by canUserModifyCluster regardless of the user's group membership.
func TestReadOnlyClusterBlocksMutation(t *testing.T) {
	viper.Set("cluster.admin_groups", []string{"platform-admins"})
	viper.Set("cluster.creator_groups", []string{"developers"})
	t.Cleanup(func() {
		viper.Set("cluster.admin_groups", nil)
		viper.Set("cluster.creator_groups", nil)
	})

	s := &Server{}

	admin := &auth.UserInfo{
		Sub:      "admin-user",
		Username: "admin",
		Groups:   []string{"platform-admins"},
		IsAdmin:  true,
	}

	dev := &auth.UserInfo{
		Sub:      "dev-user",
		Username: "dev",
		Groups:   []string{"developers"},
		IsAdmin:  false,
	}

	mutating := &watcher.ClusterInfo{
		Name:      "my-cluster",
		Namespace: "default",
		ReadOnly:  false,
		Creator:   "dev",
		Groups:    []string{"developers"},
	}

	frozen := &watcher.ClusterInfo{
		Name:      "frozen-cluster",
		Namespace: "default",
		ReadOnly:  true,
		Creator:   "dev",
		Groups:    []string{"developers"},
	}

	// Non-admin can modify a non-read-only cluster
	if !s.canUserModifyCluster(dev, mutating) {
		t.Fatal("expected dev to be able to modify a non-read-only cluster")
	}

	// Admin can modify a non-read-only cluster
	if !s.canUserModifyCluster(admin, mutating) {
		t.Fatal("expected admin to be able to modify a non-read-only cluster")
	}

	// Nobody can modify a read-only cluster — not even the creator
	if s.canUserModifyCluster(dev, frozen) {
		t.Fatal("expected dev to be blocked from modifying a read-only cluster")
	}

	// Not even an admin can modify a read-only cluster
	if s.canUserModifyCluster(admin, frozen) {
		t.Fatal("expected admin to be blocked from modifying a read-only cluster")
	}

	// Devmode does not override the read-only guard (devmode only affects
	// CheckUserGroups, which runs after the ReadOnly check).
	auth.SetDevMode(true)
	t.Cleanup(func() { auth.SetDevMode(false) })

	if s.canUserModifyCluster(dev, frozen) {
		t.Fatal("expected read-only to block mutation even in devmode")
	}
}

// A user without a name must not count as the creator of a cluster whose
// creator is unknown.
func TestUnknownCreatorIsNobody(t *testing.T) {
	viper.Set("cluster.admin_groups", []string{"platform-admins"})
	viper.Set("cluster.creator_groups", []string{"developers"})
	t.Cleanup(func() {
		viper.Set("cluster.admin_groups", nil)
		viper.Set("cluster.creator_groups", nil)
	})
	s := &Server{}
	user := &auth.UserInfo{Sub: "x", Groups: []string{"developers"}}
	if s.canUserModifyCluster(user, &watcher.ClusterInfo{Name: "c", Namespace: "default"}) {
		t.Fatal("anyone could modify a cluster without a creator")
	}
}

// Without admin groups in the configuration nobody is an admin by accident.
func TestNoConfiguredAdminGroupsIsNobody(t *testing.T) {
	viper.Set("cluster.admin_groups", nil)
	viper.Set("cluster.creator_groups", nil)
	s := &Server{}
	target := &watcher.ClusterInfo{Name: "c", Namespace: "default", Creator: "someone", Groups: []string{"team"}}
	if s.canUserModifyCluster(&auth.UserInfo{Username: "x", Groups: []string{"other"}}, target) {
		t.Fatal("anyone could modify any cluster")
	}
	if !s.canUserModifyCluster(&auth.UserInfo{Username: "x", Groups: []string{"cluster-admin"}}, target) {
		t.Fatal("the default admin group must keep working")
	}
}

func TestSlowAnswersAndPanics(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(recoverPanics())
	router.GET("/slow", func(c *gin.Context) {
		allowSlowAnswer(c, 5*time.Second)
		time.Sleep(200 * time.Millisecond)
		c.String(http.StatusOK, "done")
	})
	router.GET("/broken", func(*gin.Context) { panic("oops") })
	server := httptest.NewUnstartedServer(router)
	server.Config.WriteTimeout = 50 * time.Millisecond
	server.Start()
	defer server.Close()

	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(previous)

	for path, want := range map[string]int{"/slow": http.StatusOK, "/broken": http.StatusInternalServerError} {
		answer, err := http.Get(server.URL + path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		answer.Body.Close()
		if answer.StatusCode != want {
			t.Errorf("%s: %d", path, answer.StatusCode)
		}
	}
	if !strings.Contains(log.String(), "oops") || !strings.Contains(log.String(), "server_test.go") {
		t.Errorf("the panic and its place must be logged: %s", &log)
	}
}

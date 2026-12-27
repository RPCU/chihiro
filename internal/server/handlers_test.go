package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"

	"github.com/Bealvio/chihiro/internal/auth"
	"github.com/Bealvio/chihiro/internal/cluster"
	"github.com/Bealvio/chihiro/internal/watcher"
)

// fakeKubernetes serves CAPI Clusters from memory and records what is written.
type fakeKubernetes struct {
	mutex    sync.Mutex
	clusters map[string]map[string]any // "namespace/name"
	written  []string
}

func (f *fakeKubernetes) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	const api = "/apis/cluster.x-k8s.io/v1beta2"
	version := map[string]any{"groupVersion": "cluster.x-k8s.io/v1beta2", "version": "v1beta2"}
	path := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, api), "/"), "/")
	switch {
	case r.URL.Path == "/apis":
		reply(map[string]any{"kind": "APIGroupList", "apiVersion": "v1", "groups": []any{
			map[string]any{"name": "cluster.x-k8s.io", "versions": []any{version}, "preferredVersion": version},
		}})
	case r.URL.Path == api:
		reply(map[string]any{"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": "cluster.x-k8s.io/v1beta2", "resources": []any{
			map[string]any{"name": "clusters", "namespaced": true, "kind": "Cluster"},
		}})
	case r.URL.Path == api+"/clusters":
		items := []any{}
		for _, c := range f.clusters {
			items = append(items, c)
		}
		reply(map[string]any{"kind": "ClusterList", "apiVersion": "cluster.x-k8s.io/v1beta2", "metadata": map[string]any{}, "items": items})
	case strings.HasPrefix(r.URL.Path, api+"/namespaces/") && len(path) == 4:
		key := path[1] + "/" + path[3]
		if r.Method == http.MethodPut {
			var changed map[string]any
			_ = json.NewDecoder(r.Body).Decode(&changed)
			f.clusters[key] = changed
			f.written = append(f.written, key)
		}
		if c, ok := f.clusters[key]; ok {
			reply(c)
			return
		}
		fallthrough
	default:
		w.WriteHeader(http.StatusNotFound)
		reply(map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "code": 404})
	}
}

func testCluster(namespace, name string, workers ...int) map[string]any {
	groups := []any{}
	for i, n := range workers {
		groups = append(groups, map[string]any{"name": fmt.Sprintf("w%d", i), "class": "default-worker", "replicas": n})
	}
	return map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta2", "kind": "Cluster",
		"metadata": map[string]any{
			"name": name, "namespace": namespace,
			"labels":      map[string]any{"app.kubernetes.io/managed-by": "chihiro"},
			"annotations": map[string]any{"chihiro.io/groups": "team"},
		},
		"spec": map[string]any{"topology": map[string]any{
			"version":      "v1.36.0",
			"controlPlane": map[string]any{"replicas": 1},
			"workers":      map[string]any{"machineDeployments": groups},
		}},
	}
}

// testServer is a Server on a fake management cluster, without its routes.
func testServer(t *testing.T, clusters ...map[string]any) (*Server, *fakeKubernetes) {
	t.Helper()
	gin.SetMode(gin.ReleaseMode)
	kube := &fakeKubernetes{clusters: map[string]map[string]any{}}
	for _, c := range clusters {
		meta := c["metadata"].(map[string]any)
		kube.clusters[meta["namespace"].(string)+"/"+meta["name"].(string)] = c
	}
	api := httptest.NewServer(kube)
	t.Cleanup(api.Close)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	content := `{"apiVersion":"v1","kind":"Config","current-context":"c","clusters":[{"name":"c","cluster":{"server":"` + api.URL +
		`"}}],"contexts":[{"name":"c","context":{"cluster":"c","user":"u"}}],"users":[{"name":"u","user":{}}]}`
	if err := os.WriteFile(kubeconfig, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	viper.Set("cluster.admin_groups", []string{"admins"})
	viper.Set("cluster.creator_groups", []string{"team"})
	editable := map[string]any{"editable": true, "label": "x"}
	viper.Set("cluster.injections", map[string]any{
		"controlplanereplicas": map[string]any{"editable": true, "path": "spec.topology.controlPlane.replicas"},
		"nodes":                map[string]any{"editable": true, "path": "spec.topology.workers.machineDeployments[0].replicas"},
		"workergroups":         map[string]any{"editable": true, "path": "spec.topology.workers.machineDeployments"},
		"groups":               editable,
	})
	viper.Set("cluster.parameters", map[string]any{
		"workers": map[string]any{"editable": true, "type": "number", "path": "spec.topology.workers.machineDeployments[0].replicas"},
	})
	t.Cleanup(viper.Reset)
	w, err := watcher.NewClusterWatcher(kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	w.RefreshAndBroadcast(context.Background())
	return &Server{
		watcher: w,
		manager: cluster.NewManager(w.GetClient(), w.GetClusterGVR(), w.GetConfig(), true),
	}, kube
}

// call runs a handler as a member of "team" for the cluster called name.
func call(handler gin.HandlerFunc, name, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPut, "/?namespace=mgmt", strings.NewReader(body))
	user := &auth.UserInfo{Sub: "1", Username: "someone", Groups: []string{"team"}}
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), auth.UserContextKey, user))
	c.Params = gin.Params{{Key: "name", Value: name}}
	handler(c)
	return w
}

// The page names the namespace in the body. It used to be ignored for these
// two, so only clusters in the default namespace could be scaled.
func TestScalingUsesTheNamespaceAsked(t *testing.T) {
	s, kube := testServer(t, testCluster("capi-system", "a", 1), testCluster("mgmt", "a", 1), testCluster("mgmt", "b", 1))
	for name, w := range map[string]*httptest.ResponseRecorder{
		"control plane": call(s.handleEditClusterControlPlane, "b", `{"namespace":"mgmt","controlPlaneReplicas":3}`),
		"nodes":         call(s.handleEditClusterNodes, "b", `{"namespace":"mgmt","nodes":2}`),
	} {
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if len(kube.written) != 2 || kube.written[0] != "mgmt/b" || kube.written[1] != "mgmt/b" {
		t.Errorf("changed %v", kube.written)
	}
}

// Every way to grow a cluster counts against the limits, and counts what is
// really written.
func TestLimitsHoldForEdits(t *testing.T) {
	s, kube := testServer(t, testCluster("mgmt", "a", 2, 2), testCluster("mgmt", "b", 4))
	viper.Set("cluster.limits.max_total_nodes", 10)
	viper.Set("cluster.limits.max_total_cp", 4)
	for name, test := range map[string]struct {
		handler gin.HandlerFunc
		body    string
	}{
		"nodes, set on both groups": {s.handleEditClusterNodes, `"nodes":4`},
		"control plane":             {s.handleEditClusterControlPlane, `"controlPlaneReplicas":5`},
		"as a parameter":            {s.handleEditClusterParameter, `"key":"workers","value":"9"`},
		"worker groups":             {s.handleEditWorkerGroups, `"workerGroups":[{"name":"w","class":"c","replicas":7}]`},
		"two names for one number":  {s.handleEditWorkerGroups, `"workerGroups":[{"name":"w","class":"c","replicas":7,"Replicas":1}]`},
		"numbers that overflow": {
			s.handleEditWorkerGroups,
			`"workerGroups":[{"name":"w","class":"c","replicas":2147483647},{"name":"x","class":"c","replicas":2147483647}]`,
		},
		"negative": {s.handleEditWorkerGroups, `"workerGroups":[{"name":"w","class":"c","replicas":20},{"name":"x","class":"c","replicas":-19}]`},
	} {
		if w := call(test.handler, "a", `{"namespace":"mgmt",`+test.body+`}`); w.Code == http.StatusOK {
			t.Errorf("%s: went over the limit", name)
		}
	}
	if len(kube.written) != 0 {
		t.Errorf("changed %v", kube.written)
	}

	if w := call(s.handleEditWorkerGroups, "a", `{"namespace":"mgmt","workerGroups":[{"name":"w","class":"c","replicas":6}]}`); w.Code != http.StatusOK {
		t.Errorf("within the limit: %d %s", w.Code, w.Body)
	}
	viper.Set("cluster.limits.max_total_nodes", 5)
	if w := call(s.handleEditWorkerGroups, "a", `{"namespace":"mgmt","workerGroups":[{"name":"w","class":"c","replicas":5}]}`); w.Code != http.StatusOK {
		t.Errorf("a fleet over the limit must be able to shrink: %d %s", w.Code, w.Body)
	}
}

func TestFieldsReservedToOtherGroups(t *testing.T) {
	existing := testCluster("mgmt", "a", 1)
	existing["metadata"].(map[string]any)["annotations"].(map[string]any)["chihiro.io/worker-groups"] = `[{"name":"w","flavor":"huge","replicas":1}]`
	s, kube := testServer(t, existing)
	admins := []any{"admins"}
	viper.Set("cluster.template", "spec:\n  open: {{ chihiro.open }}\n  secret: {{ chihiro.reserved }}\n")
	viper.Set("cluster.parameters", map[string]any{
		"open":     map[string]any{"default": "a"},
		"reserved": map[string]any{"default": "b", "visible_groups": admins},
	})
	viper.Set("cluster.worker_group_fields", map[string]any{
		"name":     map[string]any{},
		"replicas": map[string]any{"type": "number"},
		"flavor":   map[string]any{"default": "small", "visible_groups": admins},
	})

	create := func(parameters string) *httptest.ResponseRecorder {
		return call(
			s.handlePreviewCluster,
			"",
			`{"name":"new","groups":"team","workerGroups":[{"name":"w","flavor":"huge","replicas":1}],"parameters":`+parameters+`}`,
		)
	}
	if w := create(`{"Reserved":"mine"}`); w.Code != http.StatusForbidden {
		t.Errorf("a reserved parameter was accepted: %d %s", w.Code, w.Body)
	}
	w := create(`{"open":"mine"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "open: mine") || !strings.Contains(w.Body.String(), "secret: b") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "huge") || !strings.Contains(w.Body.String(), "small") {
		t.Errorf("a reserved worker group field was accepted: %s", w.Body)
	}

	w = call(s.handleEditWorkerGroups, "a", `{"namespace":"mgmt","workerGroups":[{"name":"w","replicas":2},{"name":"x","flavor":"huge","replicas":1}]}`)
	written, _ := json.Marshal(kube.clusters["mgmt/a"]["spec"])
	if w.Code != http.StatusOK || strings.Count(string(written), "huge") != 1 || strings.Count(string(written), "small") != 1 {
		t.Errorf("the hidden field must keep its value, and the new group the default: %d %s", w.Code, written)
	}
}

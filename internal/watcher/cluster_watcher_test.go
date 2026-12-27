package watcher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/Bealvio/chihiro/internal/cluster"
)

var testGVR = schema.GroupVersionResource{Group: "cluster.x-k8s.io", Version: "v1beta2", Resource: "clusters"}

func testWatcher(objects ...runtime.Object) *ClusterWatcher {
	return &ClusterWatcher{
		client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{testGVR: "ClusterList"}, objects...),
		clusterGVR:     testGVR,
		clusters:       map[string]*ClusterInfo{},
		clusterSources: map[string]map[string]bool{},
		checkNow:       make(chan struct{}, 1),
		adminGroups:    []string{"admins"},
	}
}

func testObject(namespace, name, version string, labels map[string]any, endpoint string) *unstructured.Unstructured {
	object := map[string]any{
		"apiVersion": "cluster.x-k8s.io/v1beta2", "kind": "Cluster",
		"metadata": map[string]any{"namespace": namespace, "name": name, "resourceVersion": version, "labels": labels},
		"spec":     map[string]any{},
	}
	if endpoint != "" {
		object["spec"] = map[string]any{"controlPlaneEndpoint": map[string]any{"host": endpoint, "port": int64(443)}}
	}
	return &unstructured.Unstructured{Object: object}
}

func managed() map[string]any {
	return map[string]any{cluster.ManagedByLabel: cluster.ManagedByValue}
}

func names(cw *ClusterWatcher) string {
	all := ""
	for _, c := range cw.GetClusters() {
		all += c.key() + " "
	}
	return all
}

func list(version string, objects ...*unstructured.Unstructured) *unstructured.UnstructuredList {
	l := &unstructured.UnstructuredList{}
	l.SetResourceVersion(version)
	for _, o := range objects {
		l.Items = append(l.Items, *o)
	}
	return l
}

func TestSyncSelector(t *testing.T) {
	cw := testWatcher()
	readOnly := map[string]any{cluster.ManagedByLabel: cluster.ManagedByValue, cluster.ReadOnlyLabel: "true"}
	both := testObject("a", "both", "3", readOnly, "")
	cw.syncSelector(list("5", testObject("a", "x", "1", managed(), ""), testObject("b", "x", "2", managed(), ""), both), cluster.ManagedSelector)
	cw.syncSelector(list("5", both), cluster.ReadOnlySelector)
	if got := names(cw); got != "a/both a/x b/x " {
		t.Fatalf("clusters of the same name must not hide each other: %q", got)
	}

	// Deleted while no watch was running, except one that still matches the
	// other selector, and one created after the list was made.
	cw.mutex.Lock()
	cw.storeLocked(parseCluster(testObject("a", "new", "9", managed(), "")), cluster.ManagedSelector)
	cw.mutex.Unlock()
	cw.syncSelector(list("6", testObject("b", "x", "2", managed(), "")), cluster.ManagedSelector)
	if got := names(cw); got != "a/both a/new b/x " {
		t.Fatalf("got %q", got)
	}

	// An older list must not undo what a watch already said.
	cw.syncSelector(list("8", testObject("a", "new", "7", managed(), "old.example")), cluster.ManagedSelector)
	if c := cw.clusters["a/new"]; c == nil || c.APIEndpoint != "" {
		t.Fatalf("went back in time: %+v", c)
	}
}

func TestReadinessIsKeptAndRechecked(t *testing.T) {
	cw := testWatcher()
	asked := func() bool {
		select {
		case <-cw.checkNow:
			return true
		default:
			return false
		}
	}
	update := func(version, endpoint string) *ClusterInfo {
		cw.mutex.Lock()
		defer cw.mutex.Unlock()
		cw.storeLocked(parseCluster(testObject("a", "x", version, managed(), endpoint)), cluster.ManagedSelector)
		return cw.clusters["a/x"]
	}
	first := update("1", "one.example")
	if !asked() {
		t.Error("a new cluster must be checked right away")
	}
	if !cw.setReadiness(first, true, true) || cw.setReadiness(first, true, true) {
		t.Error("only a difference is a change")
	}
	if first.Ready {
		t.Error("changed a value others may be reading")
	}
	if c := update("2", "one.example"); !c.Ready || !c.KubeconfigReady || asked() {
		t.Error("an unrelated update must keep the readiness")
	}
	if c := update("3", "two.example"); c.Ready || !asked() {
		t.Error("another address must be checked again")
	}
	if cw.setReadiness(first, true, true) {
		t.Error("the answer from the old address was recorded")
	}
}

// Kubernetes ends watches regularly: what happens in between must show.
func TestWatchNoticesWhatItMissed(t *testing.T) {
	cw := testWatcher(testObject("a", "gone", "1", managed(), ""), testObject("a", "stays", "1", managed(), ""))
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = cw.watchOnce(ctx, cluster.ManagedSelector)
	}()
	waitFor(t, func() bool { return names(cw) == "a/gone a/stays " })
	stop()
	_ = cw.client.Resource(testGVR).Namespace("a").Delete(context.Background(), "gone", metav1.DeleteOptions{})

	ctx, stop = context.WithCancel(context.Background())
	defer stop()
	go func() { _ = cw.watchOnce(ctx, cluster.ManagedSelector) }()
	waitFor(t, func() bool { return names(cw) == "a/stays " })
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !condition(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("did not happen")
		}
	}
}

func TestReachability(t *testing.T) {
	elsewhere := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere = true }))
	defer other.Close()
	status := http.StatusUnauthorized
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", other.URL)
		w.WriteHeader(status)
	}))
	defer api.Close()
	for code, want := range map[int]bool{401: true, 403: true, 200: true, 500: false, 302: false} {
		status = code
		if got := testAPIEndpointReachability(context.Background(), api.URL); got != want {
			t.Errorf("%d: got %v", code, got)
		}
	}
	if elsewhere {
		t.Error("followed a redirect")
	}
}

package watcher

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Bealvio/chihiro/internal/auth"
	"github.com/Bealvio/chihiro/internal/capi"
	"github.com/Bealvio/chihiro/internal/cluster"
	"github.com/Bealvio/chihiro/internal/sveltos"
	"github.com/gorilla/websocket"
	"github.com/spf13/viper"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
)

// checkWebSocketOrigin validates the WebSocket Origin header to prevent
// cross-site WebSocket hijacking (CSRF). It uses exact host comparison rather
// than substring matching, so values like "http://localhost:8080.evil.com"
// are rejected. An origin is allowed when:
//   - its host (host:port) exactly equals the request Host (same-origin), or
//   - it exactly equals a localhost development origin, or
//   - it exactly equals one of the configured allowed_origins entries.
func checkWebSocketOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false // Reject if no origin header
	}

	originURL, err := url.Parse(origin)
	if err != nil || originURL.Host == "" {
		slog.Warn("WebSocket connection rejected due to unparseable origin", "origin", origin, "remote_addr", r.RemoteAddr)
		return false
	}

	// Same-origin: the Origin's host:port must exactly match the request Host.
	if originURL.Host == r.Host {
		return true
	}

	// Exact-match allow list: full origin URLs (scheme + host).
	allowedOrigins := []string{
		"http://localhost:8080",
		"http://127.0.0.1:8080",
	}
	if configOrigins := viper.GetString("allowed_origins"); configOrigins != "" {
		for _, o := range strings.Split(configOrigins, ",") {
			if trimmed := strings.TrimSpace(o); trimmed != "" {
				allowedOrigins = append(allowedOrigins, trimmed)
			}
		}
	}

	for _, allowed := range allowedOrigins {
		if origin == allowed {
			return true
		}
	}

	slog.Warn("WebSocket connection rejected due to invalid origin", "origin", origin, "remote_addr", r.RemoteAddr)
	return false
}

type ClusterNetwork struct {
	PodCIDRs      []string `json:"podCIDRs"`
	ServiceCIDRs  []string `json:"serviceCIDRs"`
	ServiceDomain string   `json:"serviceDomain"`
}

type ClusterInfo struct {
	Name                 string                 `json:"name"`
	Namespace            string                 `json:"namespace"`
	Phase                string                 `json:"phase"`
	Ready                bool                   `json:"ready"`
	Available            bool                   `json:"available"`
	Version              string                 `json:"version"`
	Nodes                int32                  `json:"nodes"`
	ControlPlaneReplicas int32                  `json:"controlPlaneReplicas"`
	CreatedAt            time.Time              `json:"createdAt"`
	Status               map[string]interface{} `json:"status"`
	InfraReady           bool                   `json:"infraReady"`
	ControlPlane         bool                   `json:"controlPlane"`
	Network              *ClusterNetwork        `json:"network"`
	Labels               map[string]interface{} `json:"labels"`
	Annotations          map[string]interface{} `json:"annotations"`
	APIEndpoint          string                 `json:"apiEndpoint"`
	Groups               []string               `json:"groups"`
	Creator              string                 `json:"creator"`
	Domain               string                 `json:"domain"`
	Parameters           map[string]string      `json:"parameters"`
	WorkerGroups         []cluster.WorkerGroup  `json:"workerGroups"`
	// KubeconfigReady reports whether a kubeconfig can currently be
	// reconstituted for the cluster, i.e. the control plane CR (kcp/tcp) is
	// present and exposes the kube-apiserver OIDC flags. The CAPI controllers
	// populate these asynchronously after creation, so this stays false until
	// the OIDC configuration is observable. The UI greys out the kubeconfig
	// download until both APIEndpoint and KubeconfigReady are set.
	KubeconfigReady bool `json:"kubeconfigReady"`
	// ReadOnly reports that the cluster carries the cluster.ReadOnlyLabel and
	// is therefore visible in chihiro but not managed by it. Chihiro never
	// mutates such a cluster: every mutating endpoint is refused by
	// canUserModifyCluster, and the UI hides the delete and edit controls.
	// Downloading a kubeconfig is still permitted, since that only issues a
	// per-user OIDC exec credential and changes nothing on the cluster.
	ReadOnly bool `json:"readOnly"`
	// Sveltos is the add-on deployment status reported by Sveltos
	// ClusterSummaries targeting this cluster. It is nil (omitted) when the
	// opt-in Sveltos integration is disabled, and has no profiles when the
	// integration is enabled but no profile matches the cluster.
	Sveltos *sveltos.ClusterStatus `json:"sveltos,omitempty"`

	// Structured status for the cluster page, see parseClusterDetails.
	Conditions         []Condition    `json:"conditions,omitempty"`
	ControlPlaneStatus *ReplicaStatus `json:"controlPlaneStatus,omitempty"`
	WorkersStatus      *ReplicaStatus `json:"workersStatus,omitempty"`
	FailureDomains     []string       `json:"failureDomains,omitempty"`
	ClusterClass       string         `json:"clusterClass,omitempty"`
	InfrastructureRef  *ObjectRef     `json:"infrastructureRef,omitempty"`
	ControlPlaneRef    *ObjectRef     `json:"controlPlaneRef,omitempty"`
	Paused             bool           `json:"paused,omitempty"`
	Deleting           bool           `json:"deleting,omitempty"`

	resourceVersion string
}

func (c *ClusterInfo) key() string { return sveltos.ClusterKey(c.Namespace, c.Name) }

// clusterSelectors are the label selectors the watcher lists and watches. A
// Kubernetes label selector cannot express OR across two different keys, so
// each kind of cluster gets its own List/Watch and the results are merged into
// the shared cache. A cluster matched by both selectors is stored once.
var clusterSelectors = []string{cluster.ManagedSelector, cluster.ReadOnlySelector}

const watchTime = 10 * time.Minute

// OIDCProber reports whether a kubeconfig (with its OIDC apiserver flags) can
// currently be reconstituted for a cluster. It is satisfied by
// *kubeconfig.Generator. The watcher takes it as an interface to avoid an
// import cycle (the kubeconfig package imports this package).
type OIDCProber interface {
	ProbeOIDCReady(ctx context.Context, cluster *ClusterInfo) bool
}

type ClusterWatcher struct {
	config      *rest.Config
	client      dynamic.Interface
	resolver    *capi.Resolver
	clusterGVR  schema.GroupVersionResource
	clusters    map[string]*ClusterInfo // by ClusterInfo.key; replaced, never changed in place
	mutex       sync.RWMutex
	clients     map[*websocket.Conn]*UserWebSocketClient
	upgrader    websocket.Upgrader
	adminGroups []string
	// oidcProber probes whether a kubeconfig can be reconstituted (control
	// plane OIDC flags present). Set after construction via SetOIDCProber to
	// avoid an import cycle with the kubeconfig package. May be nil, in which
	// case readiness probing is skipped and KubeconfigReady stays false.
	oidcProber OIDCProber
	// clusterSources tracks, per cluster, which of the clusterSelectors
	// currently match it. A watch scoped to a selector reports a Deleted event
	// when an object merely stops matching that selector — for example when an
	// operator removes the read-only label from a chihiro-managed cluster.
	// Dropping the cache entry on the first such event would make a cluster
	// that still exists vanish from the dashboard until the next full refresh,
	// so an entry is only removed once no selector matches it anymore.
	clusterSources map[string]map[string]bool
	// sveltosEnabled turns on the opt-in Sveltos integration; sveltosStatus
	// is the latest per-cluster snapshot from the sveltos watcher, keyed by
	// sveltos.ClusterKey(namespace, name).
	sveltosEnabled bool
	sveltosStatus  map[string]*sveltos.ClusterStatus
	// checkNow asks for a readiness check ahead of the next periodic one.
	checkNow chan struct{}
}

// EnableSveltos marks the Sveltos integration as enabled, so every cluster
// carries a (possibly empty) Sveltos status. Call once during setup, before
// Start.
func (cw *ClusterWatcher) EnableSveltos() {
	cw.mutex.Lock()
	cw.sveltosEnabled = true
	cw.mutex.Unlock()
}

// SetSveltosStatus replaces the Sveltos status snapshot, attaches it to every
// cached cluster and pushes the update to connected clients.
func (cw *ClusterWatcher) SetSveltosStatus(status map[string]*sveltos.ClusterStatus) {
	cw.mutex.Lock()
	cw.sveltosStatus = status
	// Swap in shallow copies rather than mutating in place: pointers handed
	// out by GetClustersForUser may be being marshalled concurrently.
	for key, c := range cw.clusters {
		updated := *c
		cw.attachSveltosLocked(&updated)
		cw.clusters[key] = &updated
	}
	cw.mutex.Unlock()

	cw.broadcastUpdate()
}

// attachSveltosLocked sets c.Sveltos from the current snapshot.
// Callers must hold cw.mutex and own c exclusively (not yet in the cache).
func (cw *ClusterWatcher) attachSveltosLocked(c *ClusterInfo) {
	if !cw.sveltosEnabled {
		return
	}
	if st, ok := cw.sveltosStatus[c.key()]; ok {
		c.Sveltos = st
		return
	}
	c.Sveltos = &sveltos.ClusterStatus{Profiles: []sveltos.ProfileStatus{}}
}

// storeLocked puts what a selector's list or watch returned in the cache, unless
// the cache already holds something newer. What only a readiness check can tell
// is carried over; a cluster that is new, or answers elsewhere now, is checked
// right away.
// Callers must hold cw.mutex for writing.
func (cw *ClusterWatcher) storeLocked(c *ClusterInfo, selector string) {
	key := c.key()
	if cw.clusterSources[key] == nil {
		cw.clusterSources[key] = make(map[string]bool, len(clusterSelectors))
	}
	cw.clusterSources[key][selector] = true

	previous := cw.clusters[key]
	if previous != nil {
		if newerVersion(previous.resourceVersion, c.resourceVersion) {
			return
		}
		c.KubeconfigReady = previous.KubeconfigReady
	}
	if previous != nil && previous.APIEndpoint == c.APIEndpoint {
		c.Ready = previous.Ready
	} else {
		cw.requestCheck()
	}
	cw.attachSveltosLocked(c)
	cw.clusters[key] = c
}

// dropLocked records that selector no longer matches the cluster, and forgets
// the cluster once no selector does: the object is then genuinely gone rather
// than merely relabelled.
// Callers must hold cw.mutex for writing.
func (cw *ClusterWatcher) dropLocked(key, selector string) {
	sources := cw.clusterSources[key]
	delete(sources, selector)
	if len(sources) > 0 {
		return
	}
	delete(cw.clusterSources, key)
	delete(cw.clusters, key)
}

// syncSelector makes the cache match a complete list for one selector.
func (cw *ClusterWatcher) syncSelector(list *unstructured.UnstructuredList, selector string) {
	found := make(map[string]bool, len(list.Items))
	cw.mutex.Lock()
	defer cw.mutex.Unlock()
	for i := range list.Items {
		c := parseCluster(&list.Items[i])
		found[c.key()] = true
		cw.storeLocked(c, selector)
	}
	for key, sources := range cw.clusterSources {
		if !sources[selector] || found[key] {
			continue
		}
		// Created after the list was made.
		if c := cw.clusters[key]; c != nil && newerVersion(c.resourceVersion, list.GetResourceVersion()) {
			continue
		}
		cw.dropLocked(key, selector)
	}
}

// newerVersion compares two resource versions. Unknown ones are not newer.
func newerVersion(a, b string) bool {
	x, errX := strconv.ParseUint(a, 10, 64)
	y, errY := strconv.ParseUint(b, 10, 64)
	return errX == nil && errY == nil && x > y
}

// requestCheck asks for a readiness check soon. One waiting request is enough.
func (cw *ClusterWatcher) requestCheck() {
	select {
	case cw.checkNow <- struct{}{}:
	default:
	}
}

// SetOIDCProber registers the prober used to determine whether each cluster's
// kubeconfig can be reconstituted yet. Safe to call once during setup, before
// Start.
func (cw *ClusterWatcher) SetOIDCProber(p OIDCProber) {
	cw.mutex.Lock()
	cw.oidcProber = p
	cw.mutex.Unlock()
}

// WebSocket keepalive/timeout tuning. Writes are bounded so a stuck client
// cannot block a broadcast goroutine indefinitely; the read deadline (refreshed
// on every pong) reaps dead connections that would otherwise leak a goroutine
// and a map entry.
const (
	wsWriteWait  = 10 * time.Second
	wsPongWait   = 60 * time.Second
	wsPingPeriod = (wsPongWait * 9) / 10
)

// WSPongWait is the maximum time to wait for a pong before a connection is
// considered dead. Exposed for the HTTP handler that owns the read loop.
func WSPongWait() time.Duration { return wsPongWait }

// WSPingPeriod is the interval at which the server pings each client. It is
// shorter than WSPongWait so a pong is expected before the read deadline lapses.
func WSPingPeriod() time.Duration { return wsPingPeriod }

type UserWebSocketClient struct {
	Conn   *websocket.Conn
	Groups []string
	// writeMu serializes writes to Conn. gorilla/websocket permits only one
	// concurrent writer per connection, and several goroutines (the watch
	// loop, readiness monitor, and manual refreshes) can broadcast at once.
	writeMu sync.Mutex
	// last is what the client was sent last, to not send it again.
	last []byte
}

// sendClusters sends the client its clusters if they changed. They are read
// under the write lock, so the last message always holds the latest state. A
// bounded write deadline prevents a slow or dead client from piling up work.
func (cw *ClusterWatcher) sendClusters(c *UserWebSocketClient) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	data, err := json.Marshal(map[string]any{"clusters": cw.GetClustersForUser(c.Groups)})
	if err != nil {
		slog.Error("Failed to marshal clusters for websocket", "error", err)
		return nil
	}
	if bytes.Equal(data, c.last) {
		return nil
	}
	_ = c.Conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	if err := c.Conn.WriteMessage(websocket.TextMessage, data); err != nil {
		return err
	}
	c.last = data
	return nil
}

// PingClient sends a WebSocket ping through the serialized writer. It returns an
// error if the connection is unknown or the write fails, so the caller can tear
// the connection down.
func (cw *ClusterWatcher) PingClient(conn *websocket.Conn) error {
	cw.mutex.RLock()
	client := cw.clients[conn]
	cw.mutex.RUnlock()
	if client == nil {
		return fmt.Errorf("websocket client not registered")
	}
	client.writeMu.Lock()
	defer client.writeMu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	return conn.WriteMessage(websocket.PingMessage, nil)
}

func NewClusterWatcher(kubeconfig string) (*ClusterWatcher, error) {
	var config *rest.Config
	var err error

	if kubeconfig != "" {
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		config, err = rest.InClusterConfig()
	}

	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes config: %v", err)
	}

	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %v", err)
	}

	// Resolve the served Cluster API version via discovery so we don't break
	// when the management cluster's CAPI is upgraded (e.g. v1beta1 -> v1beta2).
	resolver, err := capi.NewResolver(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create CAPI version resolver: %v", err)
	}

	clusterGVR, err := resolver.ClusterGVR()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve Cluster API version: %v", err)
	}

	// Load admin groups from config
	adminGroups := auth.AdminGroups()

	slog.Info("Initialized cluster watcher", "admin_groups", adminGroups)

	return &ClusterWatcher{
		config:         config,
		client:         client,
		resolver:       resolver,
		clusterGVR:     clusterGVR,
		clusters:       make(map[string]*ClusterInfo),
		clusterSources: make(map[string]map[string]bool),
		clients:        make(map[*websocket.Conn]*UserWebSocketClient),
		checkNow:       make(chan struct{}, 1),
		adminGroups:    adminGroups,
		upgrader: websocket.Upgrader{
			CheckOrigin: checkWebSocketOrigin,
		},
	}, nil
}

func (cw *ClusterWatcher) Start(ctx context.Context) {
	for _, selector := range clusterSelectors {
		go cw.watchClusters(ctx, selector)
	}
	go cw.monitorClusterReadiness(ctx)
}

// listClusters returns the CAPI Clusters matching the given label selector.
func (cw *ClusterWatcher) listClusters(ctx context.Context, selector string) (*unstructured.UnstructuredList, error) {
	return cw.client.Resource(cw.clusterGVR).List(ctx, metav1.ListOptions{LabelSelector: selector})
}

// watchClusters keeps the cluster cache in sync with every CAPI Cluster
// matching selector. One goroutine runs per entry in clusterSelectors.
//
// A watch ends after watchTime. Listing again before the next one also catches
// what was deleted in between.
func (cw *ClusterWatcher) watchClusters(ctx context.Context, selector string) {
	for ctx.Err() == nil {
		pause := time.Second
		if err := cw.watchOnce(ctx, selector); err != nil && ctx.Err() == nil {
			slog.Error("Failed to watch clusters, trying again", "selector", selector, "error", err)
			pause = 5 * time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

func (cw *ClusterWatcher) watchOnce(ctx context.Context, selector string) error {
	list, err := cw.listClusters(ctx, selector)
	if err != nil {
		return err
	}
	slog.Debug("Listed clusters", "selector", selector, "count", len(list.Items))
	cw.syncSelector(list, selector)
	cw.broadcastUpdate()

	watcher, err := cw.client.Resource(cw.clusterGVR).Watch(ctx, metav1.ListOptions{
		LabelSelector:   selector,
		ResourceVersion: list.GetResourceVersion(),
		TimeoutSeconds:  ptr.To(int64(watchTime.Seconds())),
	})
	if err != nil {
		return err
	}
	defer watcher.Stop()

	for event := range watcher.ResultChan() {
		if event.Type == watch.Error {
			return apierrors.FromObject(event.Object)
		}
		obj, ok := event.Object.(*unstructured.Unstructured)
		if !ok {
			slog.Warn("Unexpected object type in watch event", "type", fmt.Sprintf("%T", event.Object))
			continue
		}

		clusterInfo := parseCluster(obj)
		cw.mutex.Lock()
		switch event.Type {
		case watch.Added, watch.Modified:
			cw.storeLocked(clusterInfo, selector)
		case watch.Deleted:
			// Also reported when the object stops matching this selector but
			// still exists. While it matches another one the entry stays: that
			// selector's watch delivers the state after the relabelling.
			cw.dropLocked(clusterInfo.key(), selector)
		}
		cw.mutex.Unlock()
		cw.broadcastUpdate()
	}
	return nil
}

// parseCluster reads a Cluster object. It runs under the cache lock, so it must
// not wait for anything: whether the API answers is found out by the readiness
// check.
func parseCluster(obj *unstructured.Unstructured) *ClusterInfo {
	spec, _ := obj.Object["spec"].(map[string]interface{})
	status, _ := obj.Object["status"].(map[string]interface{})

	labels := make(map[string]interface{})
	for k, v := range obj.GetLabels() {
		labels[k] = v
	}

	annotations := make(map[string]interface{})
	for k, v := range obj.GetAnnotations() {
		annotations[k] = v
	}

	clusterInfo := &ClusterInfo{
		Name:        obj.GetName(),
		Namespace:   obj.GetNamespace(),
		CreatedAt:   obj.GetCreationTimestamp().Time,
		Status:      status,
		Labels:      labels,
		Annotations: annotations,
		// Derived from the live object rather than from the selector that
		// surfaced it, so a chihiro-managed cluster that was later frozen with
		// the read-only label is recognised on the managed watch too.
		ReadOnly: cluster.IsReadOnlyLabelValue(obj.GetLabels()[cluster.ReadOnlyLabel]),
		Deleting: obj.GetDeletionTimestamp() != nil,

		resourceVersion: obj.GetResourceVersion(),
	}
	parseClusterDetails(clusterInfo, spec, status)

	slog.Debug("Parsing cluster", "name", obj.GetName(), "namespace", obj.GetNamespace())

	if phase, ok := status["phase"].(string); ok {
		clusterInfo.Phase = phase
	}

	// Parse control plane endpoint from status (populated by the
	// infrastructure provider once the load balancer is provisioned).
	if controlPlaneEndpoint, ok := status["controlPlaneEndpoint"].(map[string]interface{}); ok {
		slog.Debug("Found controlPlaneEndpoint in status", "cluster", clusterInfo.Name, "endpoint_data", controlPlaneEndpoint)
		if host, ok := controlPlaneEndpoint["host"].(string); ok && host != "" {
			port := toInt(controlPlaneEndpoint["port"])
			if port > 0 {
				clusterInfo.APIEndpoint = fmt.Sprintf("https://%s:%d", host, port)
				slog.Debug("Parsed cluster API endpoint from status", "cluster", clusterInfo.Name, "endpoint", clusterInfo.APIEndpoint)
			} else {
				slog.Warn("controlPlaneEndpoint missing port", "cluster", clusterInfo.Name, "endpoint_data", controlPlaneEndpoint)
			}
		} else {
			slog.Warn("controlPlaneEndpoint missing host", "cluster", clusterInfo.Name, "endpoint_data", controlPlaneEndpoint)
		}
	}

	// Fallback: parse control plane endpoint from spec. CAPI sets
	// spec.controlPlaneEndpoint at creation time when the endpoint is
	// already known, before the infrastructure provider reports it in status.
	if clusterInfo.APIEndpoint == "" && spec != nil {
		if controlPlaneEndpoint, ok := spec["controlPlaneEndpoint"].(map[string]interface{}); ok {
			slog.Debug("Found controlPlaneEndpoint in spec", "cluster", clusterInfo.Name, "endpoint_data", controlPlaneEndpoint)
			if host, ok := controlPlaneEndpoint["host"].(string); ok && host != "" {
				port := toInt(controlPlaneEndpoint["port"])
				if port > 0 {
					clusterInfo.APIEndpoint = fmt.Sprintf("https://%s:%d", host, port)
					slog.Debug("Parsed cluster API endpoint from spec", "cluster", clusterInfo.Name, "endpoint", clusterInfo.APIEndpoint)
				} else {
					slog.Warn("controlPlaneEndpoint missing port in spec", "cluster", clusterInfo.Name, "endpoint_data", controlPlaneEndpoint)
				}
			} else {
				slog.Warn("controlPlaneEndpoint missing host in spec", "cluster", clusterInfo.Name, "endpoint_data", controlPlaneEndpoint)
			}
		}
	}

	// Get domain for cluster from config. No hardcoded fallback: the domain is
	// deployment-specific and a stale default would be misleading.
	clusterInfo.Domain = viper.GetString("cluster.domain")

	if conditions, ok := status["conditions"].([]interface{}); ok {
		for _, condition := range conditions {
			if condMap, ok := condition.(map[string]interface{}); ok {
				if condType, ok := condMap["type"].(string); ok && condType == "InfrastructureReady" {
					if condStatus, ok := condMap["status"].(string); ok {
						clusterInfo.InfraReady = condStatus == "True"
					}
				}
				if condType, ok := condMap["type"].(string); ok && condType == "ControlPlaneReady" {
					if condStatus, ok := condMap["status"].(string); ok {
						clusterInfo.ControlPlane = condStatus == "True"
					}
				}
				if condType, ok := condMap["type"].(string); ok && condType == "Available" {
					if condStatus, ok := condMap["status"].(string); ok {
						clusterInfo.Available = condStatus == "True"
					}
				}
			}
		}
	}

	if !clusterInfo.Available {
		if available, ok := status["available"].(bool); ok {
			clusterInfo.Available = available
		}
	}

	if spec != nil {
		if controlPlaneRef, ok := spec["controlPlaneRef"].(map[string]interface{}); ok {
			if version, ok := controlPlaneRef["version"].(string); ok {
				clusterInfo.Version = version
			}
		}
		if topology, ok := spec["topology"].(map[string]interface{}); ok {
			if version, ok := topology["version"].(string); ok {
				clusterInfo.Version = version
			}

			if controlPlane, ok := topology["controlPlane"].(map[string]interface{}); ok {
				clusterInfo.ControlPlaneReplicas = int32(toInt(controlPlane["replicas"]))
			}

			if workers, ok := topology["workers"].(map[string]interface{}); ok {
				if machineDeployments, ok := workers["machineDeployments"].([]interface{}); ok {
					totalReplicas := int32(0)
					for i, deployment := range machineDeployments {
						if depMap, ok := deployment.(map[string]interface{}); ok {
							if replicas, ok := depMap["replicas"].(int64); ok {
								totalReplicas += int32(replicas)
							} else if replicas, ok := depMap["replicas"].(float64); ok {
								totalReplicas += int32(replicas)
							} else if replicas, ok := depMap["replicas"].(int32); ok {
								totalReplicas += replicas
							} else if replicas, ok := depMap["replicas"].(int); ok {
								totalReplicas += int32(replicas)
							} else {
								slog.Warn("Machine deployment missing or invalid replicas field", "name", obj.GetName(), "deployment_index", i)
								if replicas, exists := depMap["replicas"]; exists {
									slog.Debug(
										"Unexpected replicas type",
										"name",
										obj.GetName(),
										"deployment_index",
										i,
										"type",
										fmt.Sprintf("%T", replicas),
										"value",
										replicas,
									)
								}
							}
						}
					}
					slog.Debug("Calculated total worker replicas", "name", obj.GetName(), "total_replicas", totalReplicas)
					clusterInfo.Nodes = totalReplicas
				} else {
					slog.Warn("Machine deployments field has unexpected type", "name", obj.GetName())
				}
			} else {
				slog.Warn("Workers field has unexpected type", "name", obj.GetName())
			}

		}
		if version, ok := spec["version"].(string); ok {
			clusterInfo.Version = version
		}

		if clusterNetwork, ok := spec["clusterNetwork"].(map[string]interface{}); ok {
			network := &ClusterNetwork{}

			if pods, ok := clusterNetwork["pods"].(map[string]interface{}); ok {
				if cidrBlocks, ok := pods["cidrBlocks"].([]interface{}); ok {
					for _, cidr := range cidrBlocks {
						if cidrStr, ok := cidr.(string); ok {
							network.PodCIDRs = append(network.PodCIDRs, cidrStr)
						}
					}
				}
			}

			if services, ok := clusterNetwork["services"].(map[string]interface{}); ok {
				if cidrBlocks, ok := services["cidrBlocks"].([]interface{}); ok {
					for _, cidr := range cidrBlocks {
						if cidrStr, ok := cidr.(string); ok {
							network.ServiceCIDRs = append(network.ServiceCIDRs, cidrStr)
						}
					}
				}
			}

			if serviceDomain, ok := clusterNetwork["serviceDomain"].(string); ok {
				network.ServiceDomain = serviceDomain
			}

			clusterInfo.Network = network
		}
	}

	if status != nil {
		if nodeCount, ok := status["nodeCount"].(float64); ok {
			clusterInfo.Nodes = int32(nodeCount)
		}
		if nodeCount, ok := status["nodeCount"].(int32); ok {
			clusterInfo.Nodes = nodeCount
		}
		if nodeCount, ok := status["nodeCount"].(int); ok {
			clusterInfo.Nodes = int32(nodeCount)
		}
		if infra, ok := status["infrastructure"].(map[string]interface{}); ok {
			if ready, ok := infra["ready"].(bool); ok && ready {
				if nodeCount, ok := infra["nodeCount"].(float64); ok {
					clusterInfo.Nodes = int32(nodeCount)
				}
			}
		}
		if cp, ok := status["controlPlane"].(map[string]interface{}); ok {
			if nodeCount, ok := cp["replicas"].(float64); ok {
				clusterInfo.Nodes = int32(nodeCount)
			}
			if nodeCount, ok := cp["readyReplicas"].(float64); ok {
				clusterInfo.Nodes = int32(nodeCount)
			}
		}
	}

	if groupsValue, exists := clusterInfo.Annotations["chihiro.io/groups"]; exists {
		if groupsStr, ok := groupsValue.(string); ok && groupsStr != "" {
			groups := strings.Split(groupsStr, ",")
			for i, group := range groups {
				groups[i] = strings.TrimSpace(group)
			}
			clusterInfo.Groups = groups
			slog.Debug("Parsed cluster groups", "cluster", clusterInfo.Name, "groups", clusterInfo.Groups)
		}
	}

	if wgValue, exists := clusterInfo.Annotations["chihiro.io/worker-groups"]; exists {
		if wgStr, ok := wgValue.(string); ok && wgStr != "" {
			var workerGroups []cluster.WorkerGroup
			if err := json.Unmarshal([]byte(wgStr), &workerGroups); err == nil {
				clusterInfo.WorkerGroups = workerGroups
				slog.Debug("Parsed cluster worker groups", "cluster", clusterInfo.Name, "worker_groups", len(workerGroups))
			} else {
				slog.Warn("Failed to parse worker-groups annotation", "cluster", clusterInfo.Name, "error", err)
			}
		}
	}

	if creatorValue, exists := clusterInfo.Annotations["chihiro.io/creator"]; exists {
		if creatorStr, ok := creatorValue.(string); ok {
			clusterInfo.Creator = creatorStr
			slog.Debug("Parsed cluster creator", "cluster", clusterInfo.Name, "creator", clusterInfo.Creator)
		}
	}

	if paramsValue, exists := clusterInfo.Annotations["chihiro.io/parameters"]; exists {
		if paramsStr, ok := paramsValue.(string); ok && paramsStr != "" {
			params := make(map[string]string)
			if err := json.Unmarshal([]byte(paramsStr), &params); err == nil {
				clusterInfo.Parameters = params
				slog.Debug("Parsed cluster parameters", "cluster", clusterInfo.Name, "param_count", len(params))
			} else {
				slog.Warn("Failed to parse cluster parameters annotation", "cluster", clusterInfo.Name, "error", err)
			}
		}
	}

	return clusterInfo
}

// sortClusters orders clusters by age, newest first (CreatedAt descending),
// with the name, then the namespace as a stable tie-breaker. The watcher stores clusters in
// a map, whose iteration order is nondeterministic, so every consumer-facing
// slice is sorted here to keep the displayed ordering consistent across
// rebuilds and WebSocket updates.
func sortClusters(clusters []*ClusterInfo) {
	sort.SliceStable(clusters, func(i, j int) bool {
		if !clusters[i].CreatedAt.Equal(clusters[j].CreatedAt) {
			return clusters[i].CreatedAt.After(clusters[j].CreatedAt)
		}
		if clusters[i].Name != clusters[j].Name {
			return clusters[i].Name < clusters[j].Name
		}
		return clusters[i].Namespace < clusters[j].Namespace
	})
}

func (cw *ClusterWatcher) GetClusters() []*ClusterInfo {
	cw.mutex.RLock()
	defer cw.mutex.RUnlock()

	clusters := make([]*ClusterInfo, 0, len(cw.clusters))
	for _, cluster := range cw.clusters {
		clusters = append(clusters, cluster)
	}
	sortClusters(clusters)
	return clusters
}

func (cw *ClusterWatcher) GetClustersForUser(userGroups []string) []*ClusterInfo {
	cw.mutex.RLock()
	defer cw.mutex.RUnlock()

	clusters := make([]*ClusterInfo, 0)
	for _, cluster := range cw.clusters {
		if cw.canUserAccessCluster(cluster, userGroups) {
			clusters = append(clusters, cluster)
		}
	}
	sortClusters(clusters)
	return clusters
}

func (cw *ClusterWatcher) canUserAccessCluster(cluster *ClusterInfo, userGroups []string) bool {
	// Devmode grants access to every chihiro-managed cluster so the dashboard
	// renders exactly as it would for an admin in a real deployment.
	if auth.DevModeEnabled() {
		return true
	}

	userGroupMap := make(map[string]bool)
	for _, group := range userGroups {
		userGroupMap[strings.TrimSpace(group)] = true
	}

	// Check if user is in admin groups first (admin groups can see ALL chihiro-managed clusters)
	for _, adminGroup := range cw.adminGroups {
		if userGroupMap[adminGroup] {
			slog.Debug("User has admin access to all clusters", "user_groups", userGroups, "admin_group", adminGroup, "cluster", cluster.Name)
			return true
		}
	}

	// Non-admin users need group-based access
	// If cluster has no group annotations, deny access (secure by default)
	if cluster.Annotations == nil {
		return false
	}

	groupsValue, exists := cluster.Annotations["chihiro.io/groups"]
	if !exists {
		return false
	}

	groupsStr, ok := groupsValue.(string)
	if !ok || groupsStr == "" {
		return false
	}

	// Parse cluster groups
	clusterGroups := strings.Split(groupsStr, ",")
	for i, group := range clusterGroups {
		clusterGroups[i] = strings.TrimSpace(group)
	}

	// Check if user has any of the required groups
	for _, requiredGroup := range clusterGroups {
		if requiredGroup != "" && userGroupMap[requiredGroup] {
			slog.Debug("User has cluster-specific access", "user_groups", userGroups, "cluster_group", requiredGroup, "cluster", cluster.Name)
			return true
		}
	}

	return false
}

// probeClient asks clusters whether they answer. It sends no credentials and
// only looks at the status, so the certificate does not matter. A cluster's
// address must not lead it anywhere else.
var probeClient = &http.Client{
	Timeout: 5 * time.Second,
	Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		IdleConnTimeout: 90 * time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// testAPIEndpointReachability tests if the cluster API endpoint is reachable
func testAPIEndpointReachability(ctx context.Context, endpoint string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/api", nil)
	if err != nil {
		slog.Warn("Invalid API endpoint", "endpoint", endpoint, "error", err)
		return false
	}
	resp, err := probeClient.Do(request)
	if err != nil {
		slog.Debug("API endpoint unreachable", "endpoint", endpoint, "error", err)
		return false
	}
	defer resp.Body.Close()
	// Read to the end, so the connection can be used again.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	// A working API server responds to /api. 200 means anonymous access is
	// allowed; 401/403 mean the server is up and authenticating/authorizing
	// requests (just rejecting this unauthenticated one) — all indicate the
	// endpoint is reachable and ready.
	switch resp.StatusCode {
	case http.StatusOK, http.StatusUnauthorized, http.StatusForbidden:
		return true
	}
	slog.Debug("API endpoint returned unexpected status", "endpoint", endpoint, "status_code", resp.StatusCode)
	return false
}

// monitorClusterReadiness periodically checks cluster readiness and updates status
func (cw *ClusterWatcher) monitorClusterReadiness(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second) // Check every 30 seconds
	defer ticker.Stop()

	slog.Info("Starting cluster readiness monitoring", "interval", "30s")

	for {
		select {
		case <-ctx.Done():
			slog.Info("Stopping cluster readiness monitoring")
			return
		case <-ticker.C:
		case <-cw.checkNow:
		}
		cw.checkAllClustersReadiness(ctx)
	}
}

// checkAllClustersReadiness checks readiness for all clusters and updates their
// status. Only the monitor calls it, so checks never overlap.
func (cw *ClusterWatcher) checkAllClustersReadiness(ctx context.Context) {
	cw.mutex.RLock()
	prober := cw.oidcProber
	cw.mutex.RUnlock()

	// All at once: one cluster that does not answer must not delay the others.
	var wait sync.WaitGroup
	for _, c := range cw.GetClusters() {
		wait.Go(func() {
			checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			ready := c.APIEndpoint != "" && testAPIEndpointReachability(checkCtx, c.APIEndpoint)
			// Whether a kubeconfig can be made: the CAPI controllers add the
			// OIDC flags to the control plane some time after its creation.
			kubeconfigReady := prober != nil && prober.ProbeOIDCReady(checkCtx, c)
			if ctx.Err() == nil && cw.setReadiness(c, ready, kubeconfigReady) {
				cw.broadcastUpdate()
			}
		})
	}
	wait.Wait()
}

// setReadiness records the result of checking c and reports whether it changes
// anything.
func (cw *ClusterWatcher) setReadiness(c *ClusterInfo, ready, kubeconfigReady bool) bool {
	cw.mutex.Lock()
	defer cw.mutex.Unlock()
	current := cw.clusters[c.key()]
	if current == nil || current.APIEndpoint != c.APIEndpoint {
		return false // gone, or moved during the check: that asked for a new one
	}
	if current.Ready == ready && current.KubeconfigReady == kubeconfigReady {
		return false
	}
	slog.Info("Cluster readiness changed", "cluster", c.Name, "namespace", c.Namespace, "endpoint", c.APIEndpoint,
		"ready", ready, "kubeconfig_ready", kubeconfigReady)
	// A copy: others may be reading the current one.
	updated := *current
	updated.Ready, updated.KubeconfigReady = ready, kubeconfigReady
	cw.clusters[c.key()] = &updated
	return true
}

// broadcastUpdate sends every connected client its clusters. It does not wait
// for them: a client on a bad connection must not hold up the others.
func (cw *ClusterWatcher) broadcastUpdate() {
	cw.mutex.RLock()
	defer cw.mutex.RUnlock()
	for _, client := range cw.clients {
		go func() {
			if err := cw.sendClusters(client); err != nil {
				client.Conn.Close()
				cw.RemoveWebSocketClient(client.Conn)
			}
		}()
	}
}

func (cw *ClusterWatcher) AddWebSocketClient(conn *websocket.Conn, userGroups []string) {
	client := &UserWebSocketClient{
		Conn:   conn,
		Groups: userGroups,
	}
	cw.mutex.Lock()
	cw.clients[conn] = client
	cw.mutex.Unlock()

	// A failure shows in the caller's read loop.
	_ = cw.sendClusters(client)
}

func (cw *ClusterWatcher) RemoveWebSocketClient(conn *websocket.Conn) {
	cw.mutex.Lock()
	delete(cw.clients, conn)
	cw.mutex.Unlock()
}

func (cw *ClusterWatcher) GetUpgrader() *websocket.Upgrader {
	return &cw.upgrader
}

// GetConfig returns how Chihiro reaches the management cluster.
func (cw *ClusterWatcher) GetConfig() *rest.Config {
	return cw.config
}

func (cw *ClusterWatcher) GetClient() dynamic.Interface {
	return cw.client
}

// GetResolver returns the CAPI version resolver used to discover served API
// versions at runtime.
func (cw *ClusterWatcher) GetResolver() *capi.Resolver {
	return cw.resolver
}

// GetClusterGVR returns the resolved GroupVersionResource for core CAPI clusters.
func (cw *ClusterWatcher) GetClusterGVR() schema.GroupVersionResource {
	return cw.clusterGVR
}

// RefreshAndBroadcast forces an immediate refresh of the cluster list from Kubernetes
// and broadcasts the update to all connected WebSocket clients.
// This is useful after create/delete operations to ensure clients see changes immediately.
func (cw *ClusterWatcher) RefreshAndBroadcast(ctx context.Context) {
	slog.Debug("Forcing cluster list refresh and broadcast")

	// Fetch the latest clusters for every selector before touching the cache,
	// so a partial failure cannot wipe clusters we simply failed to re-list.
	lists := make(map[string]*unstructured.UnstructuredList, len(clusterSelectors))
	for _, selector := range clusterSelectors {
		list, err := cw.listClusters(ctx, selector)
		if err != nil {
			slog.Error("Failed to refresh clusters", "selector", selector, "error", err)
			return
		}
		slog.Debug("Refreshed cluster list", "selector", selector, "count", len(list.Items))
		lists[selector] = list
	}

	for _, selector := range clusterSelectors {
		cw.syncSelector(lists[selector], selector)
	}
	cw.broadcastUpdate()
	cw.requestCheck()

	slog.Debug("Cluster list refreshed and broadcast complete")
}

// toInt extracts an integer from an interface{} that may be float64, int,
// int64, or json.Number. Returns 0 if the value cannot be converted.
func toInt(v interface{}) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case int32:
		return int(n)
	}
	return 0
}

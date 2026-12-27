package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/viper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/Bealvio/chihiro/internal/auth"
)

// Cluster discovery labels.
//
// Chihiro surfaces two kinds of CAPI Cluster in the dashboard:
//
//   - Managed clusters carry ManagedByLabel=ManagedByValue. Chihiro created them
//     and may mutate them, subject to the usual authorization chain.
//   - Read-only clusters carry ReadOnlyLabel="true". They are listed and their
//     kubeconfig can be downloaded, but chihiro never mutates them. This exists
//     so clusters owned by another tool (GitOps, clusterctl, a different chihiro
//     instance) can be made visible without handing chihiro write access. The
//     label is also honoured on chihiro-managed clusters, where it freezes them.
const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "chihiro"
	ReadOnlyLabel  = "chihiro.io/readonly"
)

// Label selectors derived from the discovery labels above.
//
// A Kubernetes label selector cannot express OR across two different keys, so
// the watcher runs one List/Watch per selector and merges the results. Note that
// an inequality selector such as ReadOnlyLabel!=true also matches objects that
// do not carry the key at all, which is what MutableSelector relies on.
const (
	// ManagedSelector matches every chihiro-managed cluster, including any that
	// have since been frozen with the read-only label. The watcher uses it so a
	// frozen cluster stays visible in the dashboard.
	ManagedSelector = ManagedByLabel + "=" + ManagedByValue

	// ReadOnlySelector matches every cluster explicitly marked visible-but-not-managed.
	ReadOnlySelector = ReadOnlyLabel + "=true"

	// MutableSelector matches only the clusters chihiro may actually act on. It
	// backs the cluster.limits accounting: read-only clusters are not chihiro's
	// to provision, so they must not consume the configured quota.
	MutableSelector = ManagedSelector + "," + ReadOnlyLabel + "!=true"
)

// IsReadOnlyLabelValue reports whether a ReadOnlyLabel value marks the cluster
// as read-only. Matching is case-insensitive and tolerates surrounding
// whitespace so a hand-edited manifest behaves predictably.
func IsReadOnlyLabelValue(value string) bool {
	return strings.EqualFold(strings.TrimSpace(value), "true")
}

// WorkerGroup describes a group of worker nodes. The named fields below are
// retained for backward compatibility with previously stored annotations and
// the watcher/limit code, but worker groups are otherwise generic: every value
// from the config-driven worker_group_fields schema is captured in Values
// (keyed by field key), so arbitrary fields round-trip through the API and the
// stored annotation.
type WorkerGroup struct {
	Name     string `json:"name"`
	Class    string `json:"class,omitempty"`
	Flavor   string `json:"flavor,omitempty"`
	Replicas int32  `json:"replicas"`

	// Values holds every worker_group_fields value keyed by field key. It is
	// populated from the named fields above and from any extra JSON keys.
	Values map[string]string `json:"-"`
}

// workerGroupAlias avoids infinite recursion in the custom (Un)MarshalJSON.
type workerGroupAlias WorkerGroup

// UnmarshalJSON captures the known fields plus every extra key into Values so
// generic worker_group_fields survive the round-trip from the frontend.
func (w *WorkerGroup) UnmarshalJSON(data []byte) error {
	var alias workerGroupAlias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}
	*w = WorkerGroup(alias)

	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	if w.Values == nil {
		w.Values = make(map[string]string, len(all))
	}
	for key, rawVal := range all {
		// Decode each value as a string, tolerating numbers/bools.
		var s string
		if err := json.Unmarshal(rawVal, &s); err != nil {
			var n json.Number
			if err2 := json.Unmarshal(rawVal, &n); err2 == nil {
				s = n.String()
			} else {
				var b bool
				if err3 := json.Unmarshal(rawVal, &b); err3 == nil {
					s = strconv.FormatBool(b)
				} else {
					continue
				}
			}
		}
		w.Values[key] = s
	}
	// Keep the named fields and Values in sync for legacy callers.
	w.syncValuesFromNamed()
	return nil
}

// MarshalJSON emits the named fields plus every extra Values key so the stored
// annotation preserves generic fields.
func (w WorkerGroup) MarshalJSON() ([]byte, error) {
	out := make(map[string]interface{}, len(w.Values)+4)
	for k, v := range w.Values {
		out[k] = v
	}
	out["name"] = w.Name
	if w.Class != "" {
		out["class"] = w.Class
	}
	if w.Flavor != "" {
		out["flavor"] = w.Flavor
	}
	out["replicas"] = w.Replicas
	return json.Marshal(out)
}

// syncValuesFromNamed ensures the named legacy fields are mirrored into Values
// (Values takes precedence when both are present).
func (w *WorkerGroup) syncValuesFromNamed() {
	if w.Values == nil {
		w.Values = make(map[string]string)
	}
	if _, ok := w.Values["name"]; !ok && w.Name != "" {
		w.Values["name"] = w.Name
	}
	if _, ok := w.Values["class"]; !ok && w.Class != "" {
		w.Values["class"] = w.Class
	}
	if _, ok := w.Values["flavor"]; !ok && w.Flavor != "" {
		w.Values["flavor"] = w.Flavor
	}
	if _, ok := w.Values["replicas"]; !ok && w.Replicas != 0 {
		w.Values["replicas"] = strconv.Itoa(int(w.Replicas))
	}
	// Backfill named fields from Values for legacy consumers.
	if w.Name == "" {
		w.Name = w.Values["name"]
	}
	if w.Class == "" {
		w.Class = w.Values["class"]
	}
	if w.Flavor == "" {
		w.Flavor = w.Values["flavor"]
	}
	if w.Replicas == 0 {
		if r, err := strconv.Atoi(w.Values["replicas"]); err == nil {
			w.Replicas = int32(r)
		}
	}
}

type CreateClusterRequest struct {
	Name                 string            `json:"name"`
	Version              string            `json:"version"`
	Nodes                int32             `json:"nodes"`                // Number of worker nodes (legacy, used when WorkerGroups is empty)
	ControlPlaneReplicas int32             `json:"controlPlaneReplicas"` // Number of control plane replicas
	Groups               string            `json:"groups"`               // Comma-separated list of groups
	WorkerGroups         []WorkerGroup     `json:"workerGroups"`         // Heterogeneous worker groups
	Parameters           map[string]string `json:"parameters"`           // Dynamic template parameters

	// Auto-generated fields (not from frontend)
	Namespace      string `json:"-"`
	WorkerReplicas int32  `json:"-"`
	PodCIDR        string `json:"-"`
	ServiceCIDR    string `json:"-"`
	ServiceDomain  string `json:"-"`
	Creator        string `json:"-"` // Username of the creator
}

type Manager struct {
	client     dynamic.Interface
	clusterGVR schema.GroupVersionResource

	// Changes are made with the signed-in user's own token, unless ownAccount
	// is set. See writer.
	config     *rest.Config
	ownAccount bool
}

func NewManager(client dynamic.Interface, clusterGVR schema.GroupVersionResource, config *rest.Config, ownAccount bool) *Manager {
	slog.Info("Initializing cluster manager", "clusterGVR", clusterGVR.String(), "write_with_own_account", ownAccount)
	return &Manager{
		client:     client,
		clusterGVR: clusterGVR,
		config:     config,
		ownAccount: ownAccount,
	}
}

// ErrSignInAgain means there is no usable token of the user to make a change with.
var ErrSignInAgain = errors.New("your sign-in has expired: sign out and in again, then retry")

// writer returns the client every change goes through: the user's own identity,
// so Kubernetes decides, and names the user in its audit log. Chihiro's account
// needs no right to change anything.
func (m *Manager) writer(ctx context.Context) (dynamic.Interface, error) {
	if m.ownAccount {
		return m.client, nil
	}
	user, ok := auth.GetUserFromContext(ctx)
	if !ok || user.IDToken == "" {
		return nil, ErrSignInAgain
	}
	config := rest.AnonymousClientConfig(m.config)
	config.BearerToken = user.IDToken
	return dynamic.NewForConfig(config)
}

// checkLimits refuses a cluster, new or changed, that takes the fleet over the
// configured limits. It counts the object that is about to be written rather
// than the request, so nothing in between can make the two differ. Read-only
// clusters are owned by another tool and do not count.
func (m *Manager) checkLimits(ctx context.Context, wanted *unstructured.Unstructured) error {
	for _, md := range machineDeployments(wanted.Object) {
		if parseReplicas(md["replicas"], wanted.GetName()) < 0 {
			return errors.New("a worker group cannot have a negative number of replicas")
		}
	}

	maxClusters := viper.GetInt64("cluster.limits.max_clusters")
	maxNodes := viper.GetInt64("cluster.limits.max_total_nodes")
	maxCP := viper.GetInt64("cluster.limits.max_total_cp")
	if maxClusters <= 0 && maxNodes <= 0 && maxCP <= 0 {
		return nil
	}

	list, err := m.client.Resource(m.clusterGVR).List(ctx, metav1.ListOptions{LabelSelector: MutableSelector})
	if err != nil {
		slog.Error("Failed to list Chihiro-managed clusters for limits validation", "error", err)
		return fmt.Errorf("failed to validate cluster limits: %w", err)
	}
	var otherNodes, otherCP, oldNodes, oldCP int64
	others, exists := int64(0), false
	for i := range list.Items {
		item := &list.Items[i]
		nodes, cp := clusterSize(item)
		if item.GetName() == wanted.GetName() && item.GetNamespace() == wanted.GetNamespace() {
			oldNodes, oldCP, exists = nodes, cp, true
			continue
		}
		others++
		otherNodes += nodes
		otherCP += cp
	}
	nodes, cp := clusterSize(wanted)

	// A fleet already over a limit, for example since it was lowered, can still
	// shrink.
	var refusal error
	switch {
	case !exists && maxClusters > 0 && others >= maxClusters:
		refusal = fmt.Errorf("cluster limit exceeded: current %d, maximum %d clusters allowed", others, maxClusters)
	case maxNodes > 0 && nodes > oldNodes && otherNodes+nodes > maxNodes:
		refusal = fmt.Errorf("total node limit exceeded: %d worker nodes here and %d in other clusters, maximum %d allowed", nodes, otherNodes, maxNodes)
	case maxCP > 0 && cp > oldCP && otherCP+cp > maxCP:
		refusal = fmt.Errorf("total control plane limit exceeded: %d replicas here and %d in other clusters, maximum %d allowed", cp, otherCP, maxCP)
	}
	if refusal != nil {
		slog.Warn("Change blocked by the cluster limits", "cluster", wanted.GetName(), "namespace", wanted.GetNamespace(), "reason", refusal)
	}
	return refusal
}

// clusterSize returns the worker nodes and control plane replicas a Cluster asks for.
func clusterSize(cluster *unstructured.Unstructured) (nodes, controlPlane int64) {
	for _, md := range machineDeployments(cluster.Object) {
		nodes += parseReplicas(md["replicas"], cluster.GetName())
	}
	replicas, _, _ := unstructured.NestedFieldNoCopy(cluster.Object, "spec", "topology", "controlPlane", "replicas")
	return nodes, parseReplicas(replicas, cluster.GetName())
}

func machineDeployments(cluster map[string]interface{}) []map[string]interface{} {
	field, _, _ := unstructured.NestedFieldNoCopy(cluster, "spec", "topology", "workers", "machineDeployments")
	list, _ := field.([]interface{})
	found := make([]map[string]interface{}, 0, len(list))
	for _, item := range list {
		if md, ok := item.(map[string]interface{}); ok {
			found = append(found, md)
		}
	}
	return found
}

// parseReplicas extracts a replica count from an unstructured field: int64 from
// the API, float64 from a rendered template. Returns 0 if the value is missing
// or of an unexpected type.
func parseReplicas(value interface{}, clusterName string) int64 {
	switch v := value.(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case int32:
		return int64(v)
	case int:
		return int64(v)
	case nil:
		return 0
	default:
		slog.Warn("Could not parse replicas count", "cluster", clusterName, "replicas_value", value, "replicas_type", fmt.Sprintf("%T", value))
		return 0
	}
}

// CountControlPlaneReplicas returns the total control plane replicas across all
// Chihiro-managed clusters, excluding read-only ones.
func (m *Manager) CountControlPlaneReplicas(ctx context.Context) (int64, error) {
	list, err := m.client.Resource(m.clusterGVR).List(ctx, metav1.ListOptions{
		LabelSelector: MutableSelector,
	})
	if err != nil {
		slog.Error("Failed to list Chihiro-managed clusters for control plane count", "error", err)
		return 0, fmt.Errorf("failed to count control plane replicas: %v", err)
	}
	total := int64(0)
	for i := range list.Items {
		_, replicas := clusterSize(&list.Items[i])
		total += replicas
	}
	return total, nil
}

// maxRenderedSize is more than etcd accepts for one object.
const maxRenderedSize = 2 << 20

var errTooLarge = errors.New("the parameters make the cluster definition too large")

// checkSingleLine refuses values with a line break: they are put into the YAML
// template as text, where a new line would add fields of its own.
func checkSingleLine(version string, parameters map[string]string) error {
	breaks := func(value string) bool {
		return strings.ContainsFunc(value, func(r rune) bool {
			return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
		})
	}
	if breaks(version) {
		return errors.New("the version must be a single line")
	}
	for key, value := range parameters {
		if breaks(value) {
			return fmt.Errorf("parameter %q must be a single line", key)
		}
	}
	return nil
}

// buildClusterObject renders the configured cluster template with the supplied
// request into a fully-formed unstructured Cluster object, applying the same
// parameter resolution, built-in injection, worker-group injection and
// label/annotation logic used when actually creating the cluster. It does NOT
// touch the API server (no IP-range allocation that mutates state, no limit
// validation, no create call), so it is safe to use for read-only previews as
// well as the create path. It returns the object and the resolved namespace.
func (m *Manager) buildClusterObject(req CreateClusterRequest) (*unstructured.Unstructured, string, error) {
	// Normalise worker groups: if none supplied, synthesise a single default
	// pool from the worker_group_fields schema defaults and the "nodes" field.
	if len(req.WorkerGroups) == 0 {
		nodes := req.Nodes
		if nodes <= 0 {
			nodes = 1
		}
		values := make(map[string]string)
		for _, f := range LoadWorkerGroupFields() {
			if f.Default != "" {
				values[f.Key] = f.Default
			}
		}
		if values["name"] == "" {
			values["name"] = "worker"
		}
		values["replicas"] = strconv.Itoa(int(nodes))
		wg := WorkerGroup{Values: values}
		wg.syncValuesFromNamed()
		req.WorkerGroups = []WorkerGroup{wg}
	}

	// Compute total worker replicas across all groups, keeping Values in sync.
	totalWorkerReplicas := int32(0)
	for i := range req.WorkerGroups {
		req.WorkerGroups[i].syncValuesFromNamed()
		if req.WorkerGroups[i].Replicas <= 0 {
			req.WorkerGroups[i].Replicas = 1
			req.WorkerGroups[i].Values["replicas"] = "1"
		}
		totalWorkerReplicas += req.WorkerGroups[i].Replicas
	}
	req.Nodes = totalWorkerReplicas

	// Use provided control plane replicas or default to 3
	if req.ControlPlaneReplicas <= 0 {
		req.ControlPlaneReplicas = 3
	}

	slog.Debug("Building cluster object", "name", req.Name, "worker_groups", len(req.WorkerGroups), "total_nodes", req.Nodes, "version", req.Version)

	// Set default groups if not provided
	groups := req.Groups
	if groups == "" {
		adminGroups := auth.AdminGroups()
		groups = strings.Join(adminGroups, ",")
		slog.Debug("Using admin groups as default for cluster", "cluster_name", req.Name, "groups", groups, "admin_groups", adminGroups)
	} else {
		slog.Debug("Using provided groups for cluster", "cluster_name", req.Name, "groups", groups)
	}

	// Load cluster template from config
	templateStr := viper.GetString("cluster.template")
	if templateStr == "" {
		slog.Error("No cluster template configured")
		return nil, "", fmt.Errorf("cluster template not configured in config file")
	}

	// Apply replacements to template
	serviceDomain := req.Name + ".local"

	// Built-in values that can be referenced as {{ chihiro.* }} tokens directly
	// in the template, in addition to being injected at configured YAML paths.
	// Keyed by lowercase for case-insensitive matching against the template's
	// original casing.
	builtinTokens := map[string]string{
		"name":                 req.Name,
		"version":              req.Version,
		"groups":               groups,
		"servicedomain":        serviceDomain,
		"nodes":                strconv.Itoa(int(req.Nodes)),
		"controlplanereplicas": strconv.Itoa(int(req.ControlPlaneReplicas)),
	}

	// Inject user-defined dynamic template parameters — scan template for all
	// {{ chihiro.* }} placeholders and resolve each from req.Parameters first,
	// then fall back to config defaults, then to built-in tokens.
	// Defaults may themselves contain {{ chihiro.* }} references (e.g.
	// "hephaestus-kaas-26.05-{{ chihiro.version }}"), so we loop until all
	// placeholders are resolved or no progress is made.
	if req.Parameters == nil {
		req.Parameters = make(map[string]string)
	}
	if err := checkSingleLine(req.Version, req.Parameters); err != nil {
		return nil, "", err
	}
	defaults := GetParameterDefaults()
	// Resolve boolean parameters up-front to their configured on/off strings.
	// This is kept separate from the string-default path because a boolean's
	// "off" string may legitimately be empty, which the value == "" check below
	// would otherwise treat as unresolved.
	boolResolved := resolveBooleanParameters(req.Parameters)
	resolvedParams := make(map[string]string)
	// Values may refer to other values, or to themselves. Without a bound a few
	// bytes of input grow until the memory is gone.
	tooLarge := func(placeholder, value string) bool {
		return len(templateStr)+strings.Count(templateStr, placeholder)*len(value) > maxRenderedSize
	}
	const maxIterations = 10
	for iter := 0; iter < maxIterations; iter++ {
		matches := chihiroParamRegex.FindAllStringSubmatch(templateStr, -1)
		if len(matches) == 0 {
			break
		}
		replaced := false
		for _, match := range matches {
			key := match[1]
			placeholder := fmt.Sprintf("{{ chihiro.%s }}", key)

			// Already resolved in a previous iteration — skip.
			if !strings.Contains(templateStr, placeholder) {
				continue
			}

			// Boolean parameters resolve to their on/off string (possibly empty).
			if bv, ok := boolResolved[strings.ToLower(key)]; ok {
				if tooLarge(placeholder, bv) {
					return nil, "", errTooLarge
				}
				resolvedParams[key] = bv
				slog.Info("Replacing boolean template placeholder", "cluster_name", req.Name, "key", key, "value", bv)
				templateStr = strings.ReplaceAll(templateStr, placeholder, bv)
				replaced = true
				continue
			}

			value := req.Parameters[key]
			if value == "" {
				// Config defaults come from viper which lowercases all keys, so
				// match case-insensitively against the template's original casing.
				if v, ok := defaults[key]; ok {
					value = v
				} else {
					value = defaults[strings.ToLower(key)]
				}
			}
			if value == "" {
				// Fall back to built-in tokens (name, version, nodes, …).
				value = builtinTokens[strings.ToLower(key)]
			}
			if value == "" {
				slog.Warn("Template parameter has no value and no default", "cluster_name", req.Name, "key", key)
				continue
			}
			if tooLarge(placeholder, value) {
				return nil, "", errTooLarge
			}
			resolvedParams[key] = value
			slog.Info("Replacing template placeholder", "cluster_name", req.Name, "key", key, "placeholder", placeholder, "value", value)
			templateStr = strings.ReplaceAll(templateStr, placeholder, value)
			replaced = true
		}
		if !replaced {
			break
		}
	}

	// Log any remaining unreplaced placeholders
	remainingMatches := chihiroParamRegex.FindAllString(templateStr, -1)
	if len(remainingMatches) > 0 {
		slog.Error("Unreplaced template placeholders remain", "cluster_name", req.Name, "remaining", remainingMatches)
		return nil, "", fmt.Errorf(
			"unresolved template parameters: %v — provide values in the form or set defaults in cluster.parameters config",
			remainingMatches,
		)
	}

	// Parse YAML template into unstructured object
	cluster := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(templateStr), &cluster.Object); err != nil {
		slog.Error("Failed to parse cluster template", "error", err)
		return nil, "", fmt.Errorf("failed to parse cluster template: %v", err)
	}

	// Inject built-in values at configured YAML paths. viper lowercases the
	// injection map keys, so key the builtins map by lowercase too and look up
	// case-insensitively.
	builtins := map[string]interface{}{
		"name":                 req.Name,
		"version":              req.Version,
		"groups":               groups,
		"servicedomain":        serviceDomain,
		"nodes":                req.Nodes,
		"controlplanereplicas": req.ControlPlaneReplicas,
	}
	for key, inj := range loadInjectionConfig() {
		if inj.Path == "" {
			continue
		}
		if val, ok := builtins[strings.ToLower(key)]; ok {
			setYAMLPath(cluster.Object, inj.Path, val)
		}
	}

	// Build the machineDeployments array from worker groups and inject it
	// into the topology, replacing the single placeholder from the template.
	if err := m.injectWorkerGroups(cluster.Object, req.WorkerGroups); err != nil {
		slog.Error("Failed to inject worker groups", "cluster_name", req.Name, "error", err)
		return nil, "", fmt.Errorf("failed to inject worker groups: %v", err)
	}

	// Add Chihiro-specific labels and annotations on top of template
	labels := cluster.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[ManagedByLabel] = ManagedByValue
	labels["cluster.x-k8s.io/cluster-name"] = req.Name
	labels["sveltos-agent"] = "present"
	labels["topology.cluster.x-k8s.io/owned"] = ""
	cluster.SetLabels(labels)

	annotations := cluster.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations["chihiro.io/groups"] = groups
	if req.Creator != "" {
		annotations["chihiro.io/creator"] = req.Creator
	}
	// Persist worker groups as JSON so the UI can display and edit them.
	if wgJSON, err := json.Marshal(req.WorkerGroups); err == nil {
		annotations["chihiro.io/worker-groups"] = string(wgJSON)
	} else {
		slog.Warn("Failed to marshal worker groups annotation", "cluster_name", req.Name, "error", err)
	}
	// Persist the resolved template parameters so the UI can display exactly
	// what was set for this cluster.
	if len(resolvedParams) > 0 {
		if paramsJSON, err := json.Marshal(resolvedParams); err == nil {
			annotations["chihiro.io/parameters"] = string(paramsJSON)
		} else {
			slog.Warn("Failed to marshal resolved parameters annotation", "cluster_name", req.Name, "error", err)
		}
	}
	cluster.SetAnnotations(annotations)

	slog.Debug("Added Chihiro management labels and annotations", "cluster_name", req.Name)

	gvr := m.clusterGVR

	// Force the apiVersion to the version the API server actually serves so the
	// request body matches the REST endpoint (the template may pin an older
	// version such as v1beta1 that the cluster no longer serves).
	cluster.SetAPIVersion(gvr.GroupVersion().String())
	cluster.SetKind("Cluster")

	namespace := cluster.GetNamespace()
	if namespace == "" {
		namespace = "capi-system"
	}

	return cluster, namespace, nil
}

// CreateCluster renders the configured template for the request and creates the
// resulting Cluster resource on the API server.
func (m *Manager) CreateCluster(ctx context.Context, req CreateClusterRequest) error {
	writer, err := m.writer(ctx)
	if err != nil {
		return err
	}
	cluster, namespace, err := m.buildClusterObject(req)
	if err != nil {
		return err
	}
	if err := m.checkLimits(ctx, cluster); err != nil {
		return err
	}

	if _, err := writer.Resource(m.clusterGVR).Namespace(namespace).Create(ctx, cluster, metav1.CreateOptions{}); err != nil {
		slog.Error("Failed to create cluster resource", "cluster_name", req.Name, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to create cluster: %w", err)
	}

	slog.Info(
		"Successfully created cluster",
		"name",
		req.Name,
		"namespace",
		namespace,
		"nodes",
		req.Nodes,
		"control_plane_replicas",
		req.ControlPlaneReplicas,
		"version",
		req.Version,
	)
	return nil
}

// PreviewCluster renders the configured template for the request and returns the
// resulting Cluster object as YAML, without touching the API server (no limit
// validation, no create). It is used by the form's "Preview YAML" button so a
// user can see exactly what will be applied. Note: dynamic values that are only
// resolved at creation time are computed the
// same way here, so the preview reflects the real applied manifest.
func (m *Manager) PreviewCluster(_ context.Context, req CreateClusterRequest) (string, error) {
	cluster, _, err := m.buildClusterObject(req)
	if err != nil {
		return "", err
	}

	out, err := yaml.Marshal(cluster.Object)
	if err != nil {
		slog.Error("Failed to marshal cluster preview to YAML", "cluster_name", req.Name, "error", err)
		return "", fmt.Errorf("failed to render cluster YAML: %v", err)
	}
	return string(out), nil
}

func (m *Manager) DeleteCluster(ctx context.Context, name, namespace string) error {
	writer, err := m.writer(ctx)
	if err != nil {
		return err
	}
	slog.Debug("Starting cluster deletion", "cluster_name", name, "namespace", namespace)

	gvr := m.clusterGVR

	if err := writer.Resource(gvr).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		slog.Error("Failed to delete cluster resource", "cluster_name", name, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to delete cluster: %w", err)
	}

	slog.Info("Successfully deleted cluster", "name", name, "namespace", namespace)
	return nil
}

// UpdateClusterGroups updates the groups annotation for a cluster
func (m *Manager) UpdateClusterGroups(ctx context.Context, clusterName, namespace, groups string) error {
	writer, err := m.writer(ctx)
	if err != nil {
		return err
	}
	slog.Debug("Updating cluster groups", "cluster", clusterName, "namespace", namespace, "groups", groups)

	gvr := m.clusterGVR

	// Get the current cluster
	cluster, err := m.client.Resource(gvr).Namespace(namespace).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		slog.Error("Failed to get cluster for groups update", "cluster", clusterName, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to get cluster: %w", err)
	}

	// Update the annotations
	if cluster.Object["metadata"] == nil {
		cluster.Object["metadata"] = make(map[string]interface{})
	}

	metadata := cluster.Object["metadata"].(map[string]interface{})
	if metadata["annotations"] == nil {
		metadata["annotations"] = make(map[string]interface{})
	}

	annotations := metadata["annotations"].(map[string]interface{})
	annotations["chihiro.io/groups"] = groups

	// Update the cluster
	_, err = writer.Resource(gvr).Namespace(namespace).Update(ctx, cluster, metav1.UpdateOptions{})
	if err != nil {
		slog.Error("Failed to update cluster groups", "cluster", clusterName, "namespace", namespace, "groups", groups, "error", err)
		return fmt.Errorf("failed to update cluster groups: %w", err)
	}

	slog.Info("Successfully updated cluster groups", "cluster", clusterName, "namespace", namespace, "groups", groups)
	return nil
}

// UpdateClusterNodeCount updates the number of worker nodes in a cluster
func (m *Manager) UpdateClusterNodeCount(ctx context.Context, clusterName, namespace string, nodeCount int32) error {
	writer, err := m.writer(ctx)
	if err != nil {
		return err
	}
	slog.Debug("Updating cluster node count", "cluster", clusterName, "namespace", namespace, "nodes", nodeCount)

	gvr := m.clusterGVR

	cluster, err := m.client.Resource(gvr).Namespace(namespace).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		slog.Error("Failed to get cluster for node count update", "cluster", clusterName, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to get cluster: %w", err)
	}

	for _, md := range machineDeployments(cluster.Object) {
		md["replicas"] = int64(nodeCount)
	}
	if err := m.checkLimits(ctx, cluster); err != nil {
		return err
	}

	_, err = writer.Resource(gvr).Namespace(namespace).Update(ctx, cluster, metav1.UpdateOptions{})
	if err != nil {
		slog.Error("Failed to update cluster node count", "cluster", clusterName, "namespace", namespace, "nodes", nodeCount, "error", err)
		return fmt.Errorf("failed to update cluster: %w", err)
	}

	slog.Info("Successfully updated cluster node count", "cluster", clusterName, "namespace", namespace, "nodes", nodeCount)
	return nil
}

// UpdateClusterControlPlaneReplicas updates the number of control plane
// replicas in a cluster's topology.
func (m *Manager) UpdateClusterControlPlaneReplicas(ctx context.Context, clusterName, namespace string, replicas int32) error {
	writer, err := m.writer(ctx)
	if err != nil {
		return err
	}
	slog.Debug("Updating cluster control plane replicas", "cluster", clusterName, "namespace", namespace, "replicas", replicas)

	// The bounds configured for this field.
	if field, ok := GetEditableField(viper.GetString("cluster.template"), "controlPlaneReplicas"); ok {
		if field.Min != nil && int(replicas) < *field.Min {
			return fmt.Errorf("control plane replicas must be at least %d", *field.Min)
		}
		if field.Max != nil && int(replicas) > *field.Max {
			return fmt.Errorf("control plane replicas must be at most %d", *field.Max)
		}
	}

	gvr := m.clusterGVR

	cluster, err := m.client.Resource(gvr).Namespace(namespace).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		slog.Error("Failed to get cluster for control plane update", "cluster", clusterName, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to get cluster: %w", err)
	}

	// Update the control plane replicas in the topology.
	spec, ok := cluster.Object["spec"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("cluster %s has no spec", clusterName)
	}
	topology, ok := spec["topology"].(map[string]interface{})
	if !ok {
		return fmt.Errorf("cluster %s has no topology", clusterName)
	}
	controlPlane, ok := topology["controlPlane"].(map[string]interface{})
	if !ok {
		controlPlane = make(map[string]interface{})
		topology["controlPlane"] = controlPlane
	}
	controlPlane["replicas"] = int64(replicas)
	if err := m.checkLimits(ctx, cluster); err != nil {
		return err
	}

	_, err = writer.Resource(gvr).Namespace(namespace).Update(ctx, cluster, metav1.UpdateOptions{})
	if err != nil {
		slog.Error("Failed to update cluster control plane replicas", "cluster", clusterName, "namespace", namespace, "replicas", replicas, "error", err)
		return fmt.Errorf("failed to update cluster: %w", err)
	}

	slog.Info("Successfully updated cluster control plane replicas", "cluster", clusterName, "namespace", namespace, "replicas", replicas)
	return nil
}

// UpdateClusterParameter writes an editable template parameter's value to the
// live cluster object at its configured YAML path and records the raw state in
// the chihiro.io/parameters annotation. For boolean parameters, rawState is the
// "true"/"false" toggle state and the configured on/off string is written at
// the path. The parameter must be editable and have a path configured.
func (m *Manager) UpdateClusterParameter(ctx context.Context, clusterName, namespace, key, rawState string) error {
	writer, err := m.writer(ctx)
	if err != nil {
		return err
	}
	slog.Debug("Updating cluster parameter", "cluster", clusterName, "namespace", namespace, "key", key)

	ef, ok := GetEditableField(viper.GetString("cluster.template"), key)
	if !ok || !ef.Enabled {
		return fmt.Errorf("parameter %q is not editable", key)
	}
	if ef.Path == "" {
		return fmt.Errorf("parameter %q has no configured path and cannot be edited", key)
	}

	// Compute the value written to the object and the state stored in the
	// annotation (so the UI can re-render the control correctly).
	var writeValue interface{}
	storedState := rawState
	switch ef.Type {
	case "boolean":
		if isTruthy(rawState) {
			writeValue = ef.TrueValue
			storedState = "true"
		} else {
			writeValue = ef.FalseValue
			storedState = "false"
		}
	case "number":
		if n, err := strconv.Atoi(strings.TrimSpace(rawState)); err == nil {
			writeValue = int64(n)
		} else {
			return fmt.Errorf("parameter %q expects a number", key)
		}
	default:
		writeValue = rawState
	}

	gvr := m.clusterGVR
	cluster, err := m.client.Resource(gvr).Namespace(namespace).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		slog.Error("Failed to get cluster for parameter update", "cluster", clusterName, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to get cluster: %w", err)
	}

	setYAMLPath(cluster.Object, ef.Path, writeValue)

	// Update the persisted parameters annotation so the value round-trips.
	annotations := cluster.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	params := map[string]string{}
	if existing, ok := annotations["chihiro.io/parameters"]; ok && existing != "" {
		if err := json.Unmarshal([]byte(existing), &params); err != nil {
			slog.Warn("Failed to parse existing parameters annotation; recreating", "cluster", clusterName, "error", err)
			params = map[string]string{}
		}
	}
	params[key] = storedState
	if paramsJSON, err := json.Marshal(params); err == nil {
		annotations["chihiro.io/parameters"] = string(paramsJSON)
		cluster.SetAnnotations(annotations)
	} else {
		slog.Warn("Failed to marshal parameters annotation", "cluster", clusterName, "error", err)
	}

	// Apply any fields implied by this parameter's selection (e.g. editing a
	// node-image select may imply the cluster version). The implied values are
	// merged into the changed set so dependent parameters can also be recompute.
	implied := applyImpliedFields(cluster, key, storedState)

	// Recompute any parameters that depend on this one (recompute_on: [<key>])
	// or on any implied field, and apply them in the same update so dependent
	// fields stay consistent.
	changed := map[string]string{strings.ToLower(key): storedState}
	for f, v := range implied {
		changed[f] = v
	}
	applyRecomputedDependents(cluster, changed)
	if err := m.checkLimits(ctx, cluster); err != nil {
		return err
	}

	if _, err := writer.Resource(gvr).Namespace(namespace).Update(ctx, cluster, metav1.UpdateOptions{}); err != nil {
		slog.Error("Failed to update cluster parameter", "cluster", clusterName, "namespace", namespace, "key", key, "error", err)
		return fmt.Errorf("failed to update cluster: %w", err)
	}

	slog.Info("Successfully updated cluster parameter", "cluster", clusterName, "namespace", namespace, "key", key)
	return nil
}

// ValidateVersionUpgrade checks if the new version is valid and newer than current version
func (m *Manager) ValidateVersionUpgrade(ctx context.Context, clusterName, namespace, newVersion string) error {
	// Get available versions from config
	availableVersions := viper.GetStringSlice("cluster.available_versions")
	if len(availableVersions) == 0 {
		slog.Warn("No available versions configured, skipping validation")
		return nil
	}

	// Check if the new version is in the list of available versions
	versionFound := false
	for _, version := range availableVersions {
		if version == newVersion {
			versionFound = true
			break
		}
	}

	if !versionFound {
		slog.Warn(
			"Requested version not in available versions list",
			"cluster",
			clusterName,
			"requested_version",
			newVersion,
			"available_versions",
			availableVersions,
		)
		return fmt.Errorf("version %s is not available for upgrade. Available versions: %v", newVersion, availableVersions)
	}

	// Get current cluster version
	gvr := m.clusterGVR

	cluster, err := m.client.Resource(gvr).Namespace(namespace).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		slog.Error("Failed to get cluster for version validation", "cluster", clusterName, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to get cluster: %w", err)
	}

	// Extract current version from cluster spec
	currentVersion := ""
	if spec, ok := cluster.Object["spec"].(map[string]interface{}); ok {
		if topology, ok := spec["topology"].(map[string]interface{}); ok {
			if version, ok := topology["version"].(string); ok {
				currentVersion = version
			}
		}
	}

	if currentVersion == "" {
		slog.Debug("No current version found, allowing upgrade", "cluster", clusterName)
		return nil
	}

	// Compare versions to ensure upgrade only
	if !isVersionNewer(newVersion, currentVersion) {
		slog.Warn(
			"Version upgrade blocked: new version is not newer",
			"cluster",
			clusterName,
			"current_version",
			currentVersion,
			"requested_version",
			newVersion,
		)
		return fmt.Errorf("version %s is not newer than current version %s. Only upgrades are allowed", newVersion, currentVersion)
	}

	slog.Debug("Version upgrade validation passed", "cluster", clusterName, "current_version", currentVersion, "new_version", newVersion)
	return nil
}

// isVersionNewer compares two semantic versions and returns true if version1 is newer than version2
func isVersionNewer(version1, version2 string) bool {
	// Simple semantic version comparison (v1.2.3 format)
	if version1 == "" || version2 == "" {
		return version1 != ""
	}

	v1Parts := strings.Split(strings.TrimPrefix(version1, "v"), ".")
	v2Parts := strings.Split(strings.TrimPrefix(version2, "v"), ".")

	// Pad shorter version with zeros
	maxLen := len(v1Parts)
	if len(v2Parts) > maxLen {
		maxLen = len(v2Parts)
	}

	for len(v1Parts) < maxLen {
		v1Parts = append(v1Parts, "0")
	}
	for len(v2Parts) < maxLen {
		v2Parts = append(v2Parts, "0")
	}

	for i := 0; i < maxLen; i++ {
		var v1Num, v2Num int
		fmt.Sscanf(v1Parts[i], "%d", &v1Num)
		fmt.Sscanf(v2Parts[i], "%d", &v2Num)

		if v1Num > v2Num {
			return true
		} else if v1Num < v2Num {
			return false
		}
	}

	return false // Versions are equal
}

// UpdateClusterVersion updates the Kubernetes version of a cluster
func (m *Manager) UpdateClusterVersion(ctx context.Context, clusterName, namespace, version string) error {
	writer, err := m.writer(ctx)
	if err != nil {
		return err
	}
	slog.Debug("Updating cluster version", "cluster", clusterName, "namespace", namespace, "version", version)

	// Validate version upgrade
	if err := m.ValidateVersionUpgrade(ctx, clusterName, namespace, version); err != nil {
		return err
	}

	gvr := m.clusterGVR

	cluster, err := m.client.Resource(gvr).Namespace(namespace).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		slog.Error("Failed to get cluster for version update", "cluster", clusterName, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to get cluster: %w", err)
	}

	// Update the cluster version in the topology
	if spec, ok := cluster.Object["spec"].(map[string]interface{}); ok {
		if topology, ok := spec["topology"].(map[string]interface{}); ok {
			topology["version"] = version
		}
	}

	// Recompute any parameters that depend on the version — either via
	// recompute_on or auto-detected from options that constrain the version
	// field — and write them in the same update so dependent fields such as the
	// node image name stay consistent with the new version.
	applyRecomputedDependents(cluster, map[string]string{"version": version})

	_, err = writer.Resource(gvr).Namespace(namespace).Update(ctx, cluster, metav1.UpdateOptions{})
	if err != nil {
		slog.Error("Failed to update cluster version", "cluster", clusterName, "namespace", namespace, "version", version, "error", err)
		return fmt.Errorf("failed to update cluster: %w", err)
	}

	slog.Info("Successfully updated cluster version", "cluster", clusterName, "namespace", namespace, "version", version)
	return nil
}

// injectWorkerGroups replaces the machineDeployments array in the cluster
// topology with entries generated from the supplied worker groups.
func (m *Manager) injectWorkerGroups(obj map[string]interface{}, groups []WorkerGroup) error {
	// Determine the injection path from config; fall back to the default
	// topology path.
	injPath := "spec.topology.workers.machineDeployments"
	for _, inj := range loadInjectionConfig() {
		// Not a path into one group, such as machineDeployments[0].replicas.
		if strings.HasSuffix(inj.Path, "machineDeployments") {
			injPath = inj.Path
			break
		}
	}

	fields := LoadWorkerGroupFields()
	builtins := workerGroupBuiltins(obj)

	machineDeployments := make([]interface{}, 0, len(groups))
	for _, wg := range groups {
		md, err := renderWorkerGroupMachineDeployment(wg, fields, builtins)
		if err != nil {
			return err
		}
		machineDeployments = append(machineDeployments, md)
	}

	setYAMLPath(obj, injPath, machineDeployments)
	return nil
}

// workerGroupBuiltins collects the {{ chihiro.* }} built-in tokens available to
// the worker_group_template from the already-rendered cluster object (name and
// version are the useful ones at injection time).
func workerGroupBuiltins(obj map[string]interface{}) map[string]string {
	builtins := map[string]string{}
	if meta, ok := obj["metadata"].(map[string]interface{}); ok {
		if name, ok := meta["name"].(string); ok {
			builtins["name"] = name
		}
	}
	if spec, ok := obj["spec"].(map[string]interface{}); ok {
		if topology, ok := spec["topology"].(map[string]interface{}); ok {
			if v, ok := topology["version"].(string); ok {
				builtins["version"] = v
			}
		}
	}
	return builtins
}

// UpdateClusterWorkerGroups replaces the full set of worker groups for a
// cluster, updating both the Kubernetes resource and the annotation.
func (m *Manager) UpdateClusterWorkerGroups(ctx context.Context, clusterName, namespace string, groups []WorkerGroup) error {
	writer, err := m.writer(ctx)
	if err != nil {
		return err
	}
	slog.Debug("Updating cluster worker groups", "cluster", clusterName, "namespace", namespace, "groups", len(groups))

	gvr := m.clusterGVR

	cluster, err := m.client.Resource(gvr).Namespace(namespace).Get(ctx, clusterName, metav1.GetOptions{})
	if err != nil {
		slog.Error("Failed to get cluster for worker groups update", "cluster", clusterName, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to get cluster: %w", err)
	}

	// Re-inject worker groups into the topology.
	if err := m.injectWorkerGroups(cluster.Object, groups); err != nil {
		return fmt.Errorf("failed to inject worker groups: %v", err)
	}
	if err := m.checkLimits(ctx, cluster); err != nil {
		return err
	}

	// Update the annotation.
	annotations := cluster.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	if wgJSON, err := json.Marshal(groups); err == nil {
		annotations["chihiro.io/worker-groups"] = string(wgJSON)
	}
	cluster.SetAnnotations(annotations)

	_, err = writer.Resource(gvr).Namespace(namespace).Update(ctx, cluster, metav1.UpdateOptions{})
	if err != nil {
		slog.Error("Failed to update cluster worker groups", "cluster", clusterName, "namespace", namespace, "error", err)
		return fmt.Errorf("failed to update cluster: %w", err)
	}

	slog.Info(
		"Successfully updated cluster worker groups",
		"cluster",
		clusterName,
		"namespace",
		namespace,
		"groups",
		len(groups),
	)
	return nil
}

// setYAMLPath sets a value in a nested map using a dot-separated path.
// Supports numeric indices in brackets for arrays, e.g. "spec.workers[0].replicas".
func setYAMLPath(obj map[string]interface{}, path string, value interface{}) {
	parts := parseYAMLPath(path)
	current := obj

	for i, part := range parts {
		isLast := i == len(parts)-1

		if idx, arrayIndex, ok := parseArrayIndex(part); ok {
			// This part has an array index like "machineDeployments[0]"
			var arr []interface{}
			if v, exists := current[idx]; exists {
				arr, _ = v.([]interface{})
			}
			if arr == nil {
				arr = make([]interface{}, 0)
			}

			index := arrayIndex
			// Extend array if needed
			for len(arr) <= index {
				arr = append(arr, make(map[string]interface{}))
			}

			if isLast {
				arr[index] = value
				current[idx] = arr
				return
			}
			// Persist the (possibly newly created or extended) array back into
			// its parent map before descending; otherwise non-terminal array
			// indices like "variables[0].value" would be discarded.
			current[idx] = arr
			if child, ok := arr[index].(map[string]interface{}); ok {
				current = child
			} else {
				child = make(map[string]interface{})
				arr[index] = child
				current = child
			}
			continue
		}

		if isLast {
			current[part] = value
			return
		}

		if v, exists := current[part]; exists {
			if child, ok := v.(map[string]interface{}); ok {
				current = child
			} else {
				child = make(map[string]interface{})
				current[part] = child
				current = child
			}
		} else {
			child := make(map[string]interface{})
			current[part] = child
			current = child
		}
	}
}

// parseYAMLPath splits a dot-separated path, handling bracket notation and
// single-quoted segments. Quoting lets a single segment contain dots or
// slashes, which is required for Kubernetes label/annotation keys, e.g.:
//
//	metadata.labels.'sveltos.argus.rpcu.io/cilium'
func parseYAMLPath(path string) []string {
	var parts []string
	var buf strings.Builder
	inQuote := false
	flush := func() {
		if buf.Len() > 0 {
			parts = append(parts, buf.String())
			buf.Reset()
		}
	}
	for _, r := range path {
		switch {
		case r == '\'':
			// Toggle quoting; the quote characters themselves are dropped.
			inQuote = !inQuote
		case r == '.' && !inQuote:
			flush()
		default:
			buf.WriteRune(r)
		}
	}
	flush()
	return parts
}

// parseArrayIndex checks if a part like "foo[2]" has an array index.
func parseArrayIndex(part string) (string, int, bool) {
	bracketStart := strings.Index(part, "[")
	bracketEnd := strings.Index(part, "]")
	if bracketStart > 0 && bracketEnd > bracketStart {
		key := part[:bracketStart]
		idxStr := part[bracketStart+1 : bracketEnd]
		if idx, err := strconv.Atoi(idxStr); err == nil {
			return key, idx, true
		}
	}
	return "", 0, false
}

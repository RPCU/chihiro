package kubeconfig

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/spf13/viper"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"

	"github.com/Bealvio/chihiro/internal/watcher"
)

// With a CA namespace set, only the published certificate is used and no
// Secret is ever asked for.
func TestPublishedCAReadsNoSecret(t *testing.T) {
	viper.Set("cluster.ca_namespace", "cas")
	t.Cleanup(func() { viper.Set("cluster.ca_namespace", "") })
	const pemCA = "-----BEGIN CERTIFICATE-----\nQ0E=\n-----END CERTIFICATE-----\n"
	object := func(name, ca string) runtime.Object {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"namespace": "cas", "name": name},
			"data":     map[string]any{"ca.crt": ca},
		}}
	}
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), object("mgmt.good", pemCA), object("mgmt.bad", "oops"))
	g := NewGenerator(client, nil)

	ca, err := g.getClusterCAData(context.Background(), &watcher.ClusterInfo{Namespace: "mgmt", Name: "good"}, nil)
	if err != nil || ca != base64.StdEncoding.EncodeToString([]byte(pemCA)) {
		t.Errorf("%q %v", ca, err)
	}
	for _, name := range []string{"bad", "missing"} {
		if ca, err := g.getClusterCAData(context.Background(), &watcher.ClusterInfo{Namespace: "mgmt", Name: name}, nil); err == nil {
			t.Errorf("%s: %q", name, ca)
		}
	}
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "secrets" {
			t.Errorf("asked for a Secret: %v", action)
		}
	}
}

func TestCAFromKubeconfigSecret(t *testing.T) {
	kubeconfig := `apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: QkFTRTY0Q0E=
    server: https://1.2.3.4:6443
  name: demo
`
	data := map[string]interface{}{
		"value": base64.StdEncoding.EncodeToString([]byte(kubeconfig)),
	}
	got := caFromKubeconfigSecret(data, "value")
	if got != "QkFTRTY0Q0E=" {
		t.Fatalf("got %q, want QkFTRTY0Q0E=", got)
	}
}

func TestCAFromKubeconfigSecret_Missing(t *testing.T) {
	if got := caFromKubeconfigSecret(map[string]interface{}{}, "value"); got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
	// Not base64.
	if got := caFromKubeconfigSecret(map[string]interface{}{"value": "!!!notb64"}, "value"); got != "" {
		t.Fatalf("expected empty for bad base64, got %q", got)
	}
}

func TestCAFromKubeconfigSecret_KamajiAdminKey(t *testing.T) {
	kubeconfig := `apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: S0FNQUpJQ0E=
    server: https://1.2.3.4:6443
  name: tenant
`
	data := map[string]interface{}{
		"super-admin.conf": base64.StdEncoding.EncodeToString([]byte(kubeconfig)),
	}
	got := caFromKubeconfigSecret(data, "super-admin.conf", "admin.conf", "value")
	if got != "S0FNQUpJQ0E=" {
		t.Fatalf("got %q, want S0FNQUpJQ0E=", got)
	}
}

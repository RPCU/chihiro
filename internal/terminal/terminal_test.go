package terminal

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Bealvio/chihiro/internal/terminal/handshake"
)

func TestGateHidesEverythingBeforeTheMarker(t *testing.T) {
	var out bytes.Buffer
	g := newGate(&out)
	for _, part := range []string{"echoed secret", handshake.Ready[:5], handshake.Ready[5:] + "hello", " you"} {
		if n, err := g.Write([]byte(part)); err != nil || n != len(part) {
			t.Fatal(n, err)
		}
	}
	if out.String() != "hello you" {
		t.Fatalf("got %q", out.String())
	}
}

func TestNothingIsSentBeforeTheMarker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &gatedReader{ctx: ctx, gate: newGate(&bytes.Buffer{}), next: strings.NewReader("token")}
	cancel()
	if n, err := r.Read(make([]byte, 10)); n != 0 || err == nil {
		t.Fatal("the token left before the terminal was ready")
	}
}

func TestPodIsLockedDown(t *testing.T) {
	m := &Manager{image: "img"}
	pod := m.podFor(&Request{Username: "u", Connection: &handshake.Connection{Cluster: "c", Token: "SECRET"}}, "h", time.Hour)
	raw, _ := json.Marshal(pod)
	if bytes.Contains(raw, []byte("SECRET")) {
		t.Fatal("the token is in the pod")
	}
	c := pod.Spec.Containers[0]
	if !*c.SecurityContext.ReadOnlyRootFilesystem || *c.SecurityContext.AllowPrivilegeEscalation ||
		*pod.Spec.AutomountServiceAccountToken || !*pod.Spec.SecurityContext.RunAsNonRoot || *pod.Spec.HostUsers {
		t.Fatal("not locked down")
	}
	for _, mount := range c.VolumeMounts {
		if !mount.ReadOnly && mount.MountPath != "/state" {
			t.Fatalf("%s is writable", mount.MountPath)
		}
	}
	if *pod.Spec.ActiveDeadlineSeconds != 3601 {
		t.Fatal("no deadline")
	}
}

func TestSessionLimitPerUser(t *testing.T) {
	pod := func(name, user string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{userLabel: user}},
			Status:     corev1.PodStatus{Phase: phase},
		}
	}
	m := &Manager{namespace: "ns", client: fake.NewClientset(
		pod("a", "me", corev1.PodRunning), pod("b", "me", corev1.PodPending), pod("c", "me", corev1.PodFailed), pod("d", "other", corev1.PodRunning),
	)}
	if err := m.checkLimit(context.Background(), "me"); err != nil {
		t.Fatal(err)
	}
	_, _ = m.client.CoreV1().Pods("ns").Create(context.Background(), pod("e", "me", corev1.PodRunning), metav1.CreateOptions{})
	if err := m.checkLimit(context.Background(), "me"); !errors.Is(err, ErrTooMany) {
		t.Fatalf("got %v", err)
	}
}

func TestAccessIsTheClustersAnswer(t *testing.T) {
	basic := authorizationv1.ResourceRule{Verbs: []string{"create"}, APIGroups: []string{"authorization.k8s.io"}, Resources: []string{"selfsubjectreviews"}}
	view := authorizationv1.ResourceRule{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"pods"}}
	asked := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		review := authorizationv1.SelfSubjectRulesReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "authorization.k8s.io/v1", Kind: "SelfSubjectRulesReview"},
			Status:   authorizationv1.SubjectRulesReviewStatus{ResourceRules: []authorizationv1.ResourceRule{basic}},
		}
		switch r.Header.Get("Authorization") {
		case "Bearer viewer":
			review.Status.ResourceRules = append(review.Status.ResourceRules, view)
		case "Bearer nobody":
		default:
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(review)
	}))
	defer server.Close()
	ca := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))

	a := NewAccessChecker()
	ask := func(token string) (bool, error) {
		return a.Allowed(context.Background(), &handshake.Connection{Server: server.URL, CAData: ca, Token: token})
	}
	for range 2 {
		if ok, err := ask("viewer"); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if asked != 1 {
		t.Fatalf("asked %d times", asked)
	}
	if ok, err := ask("nobody"); ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := ask("wrong"); ok || err == nil {
		t.Fatal(ok, err)
	}
}

func TestTokenExpiry(t *testing.T) {
	token := "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1700000000}`)) + ".s"
	if at, err := TokenExpiry(token); err != nil || at.Unix() != 1700000000 {
		t.Fatal(at, err)
	}
	for _, bad := range []string{"", "a.b", "a.!.c", "a.e30.c"} {
		if _, err := TokenExpiry(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

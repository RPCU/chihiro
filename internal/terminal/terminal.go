// Package terminal runs the browser terminals: one locked-down, throwaway pod
// per session, in one dedicated namespace of the management cluster, holding
// nothing but the user's own token.
package terminal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"

	"github.com/Bealvio/chihiro/internal/terminal/handshake"
)

const (
	// MaxDuration is the longest a session lasts, whatever the token's expiry.
	MaxDuration = 2 * time.Hour

	maxPerUser     = 3
	startTimeout   = 90 * time.Second
	readyTimeout   = 20 * time.Second
	cleanupTimeout = 10 * time.Second
	cleanupPeriod  = time.Minute

	appLabel      = "app.kubernetes.io/name"
	appName       = "chihiro-terminal"
	userLabel     = "chihiro.io/user"
	containerName = "terminal"
	program       = "/bin/terminal"
)

// ErrTooMany means the user, or everyone together, reached the session limit.
var ErrTooMany = errors.New("too many open terminals")

type Manager struct {
	client    kubernetes.Interface
	config    *rest.Config
	namespace string
	image     string
	sessions  sync.WaitGroup
}

// Wait gives the open sessions, already cancelled by then, a moment to delete
// their pods before Chihiro exits.
func (m *Manager) Wait() {
	done := make(chan struct{})
	go func() {
		m.sessions.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(cleanupTimeout):
	}
}

func NewManager(config *rest.Config, namespace, image string) (*Manager, error) {
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("terminal client: %w", err)
	}
	return &Manager{client: client, config: config, namespace: namespace, image: image}, nil
}

// Request describes a session. Sub identifies the user for the limit, Username
// is for the audit trail.
type Request struct {
	Sub        string
	Username   string
	Connection *handshake.Connection
	Expiry     time.Time
}

// Stream is the user's side of the session.
type Stream struct {
	Stdin  io.Reader
	Stdout io.Writer
	Sizes  remotecommand.TerminalSizeQueue
}

// Run starts a pod, hands it the connection details and joins it to the stream
// until the user leaves, ctx ends or the token expires. The pod is always
// deleted afterwards.
func (m *Manager) Run(ctx context.Context, req *Request, stream Stream) error {
	m.sessions.Add(1)
	defer m.sessions.Done()
	lifetime := min(MaxDuration, time.Until(req.Expiry))
	if lifetime <= 0 {
		return errors.New("the token has expired")
	}
	ctx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()

	user := userHash(req.Sub)
	if err := m.checkLimit(ctx, user); err != nil {
		return err
	}
	pod, err := m.client.CoreV1().Pods(m.namespace).Create(ctx, m.podFor(req, user, lifetime), metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) && bytes.Contains([]byte(err.Error()), []byte("exceeded quota")) {
			return ErrTooMany
		}
		return fmt.Errorf("create terminal pod: %w", err)
	}
	defer m.delete(pod.Name)

	if err := m.waitRunning(ctx, pod.Name); err != nil {
		return err
	}
	return m.exec(ctx, pod.Name, req.Connection, stream)
}

func (m *Manager) checkLimit(ctx context.Context, user string) error {
	pods, err := m.client.CoreV1().Pods(m.namespace).List(ctx, metav1.ListOptions{LabelSelector: userLabel + "=" + user})
	if err != nil {
		return fmt.Errorf("list terminal pods: %w", err)
	}
	open := 0
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp == nil && !finished(&pods.Items[i]) {
			open++
		}
	}
	if open >= maxPerUser {
		return ErrTooMany
	}
	return nil
}

func (m *Manager) podFor(req *Request, user string, lifetime time.Duration) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "terminal-",
			Labels:       map[string]string{appLabel: appName, userLabel: user},
			Annotations: map[string]string{
				"chihiro.io/username": req.Username,
				"chihiro.io/cluster":  req.Connection.Cluster,
			},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         ptr.To(int64(lifetime.Seconds()) + 1),
			TerminationGracePeriodSeconds: ptr.To(int64(1)),
			AutomountServiceAccountToken:  ptr.To(false),
			EnableServiceLinks:            ptr.To(false),
			// Its root is nobody on the server.
			HostUsers: ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				RunAsUser:      ptr.To(int64(65532)),
				RunAsGroup:     ptr.To(int64(65532)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:    containerName,
				Image:   m.image,
				Command: []string{program, "hold"},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false),
					ReadOnlyRootFilesystem:   ptr.To(true),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resourceQuantity("25m"),
						corev1.ResourceMemory: resourceQuantity("64Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resourceQuantity("1"),
						corev1.ResourceMemory: resourceQuantity("512Mi"),
					},
				},
				// The default /dev/shm is writable and lets programs run.
				VolumeMounts: []corev1.VolumeMount{
					{Name: "shm", MountPath: "/dev/shm", ReadOnly: true},
					// What the tools remember. The program inside forbids
					// running anything from it (terminal/sandbox.go).
					{Name: "state", MountPath: "/state"},
				},
			}},
			Volumes: []corev1.Volume{memoryVolume("shm", "1Mi"), memoryVolume("state", "32Mi")},
		},
	}
}

func memoryVolume(name, size string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
		Medium:    corev1.StorageMediumMemory,
		SizeLimit: ptr.To(resourceQuantity(size)),
	}}}
}

func (m *Manager) waitRunning(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	for {
		pod, err := m.client.CoreV1().Pods(m.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("wait for terminal pod: %w", err)
		}
		if finished(pod) {
			return fmt.Errorf("terminal pod stopped early: %s %s", pod.Status.Reason, pod.Status.Message)
		}
		if pod.Status.Phase == corev1.PodRunning {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("terminal pod did not start: %w", ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// exec is used rather than attach because what a container prints ends up in
// the cluster's logs, and this can be anything the user looks at.
func (m *Manager) exec(ctx context.Context, name string, conn *handshake.Connection, stream Stream) error {
	hello, err := json.Marshal(conn)
	if err != nil {
		return err
	}
	url := m.client.CoreV1().RESTClient().Post().Namespace(m.namespace).Resource("pods").Name(name).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: containerName,
			Command:   []string{program, "session"},
			Stdin:     true,
			Stdout:    true,
			TTY:       true,
		}, scheme.ParameterCodec).URL()
	spdy, err := remotecommand.NewSPDYExecutor(m.config, "POST", url)
	if err != nil {
		return err
	}
	websocket, err := remotecommand.NewWebSocketExecutor(m.config, "GET", url.String())
	if err != nil {
		return err
	}
	executor, err := remotecommand.NewFallbackExecutor(websocket, spdy, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	gate := newGate(stream.Stdout)
	timer := time.AfterFunc(readyTimeout, func() {
		if !gate.isOpen() {
			cancel(errors.New("the terminal did not answer"))
		}
	})
	defer timer.Stop()

	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin: &gatedReader{
			ctx:  ctx,
			gate: gate,
			next: io.MultiReader(bytes.NewReader([]byte(base64.StdEncoding.EncodeToString(hello)+"\n")), stream.Stdin),
		},
		Stdout:            gate,
		Tty:               true,
		TerminalSizeQueue: stream.Sizes,
	})
	if cause := context.Cause(ctx); cause != nil && !gate.isOpen() {
		return cause
	}
	return err
}

func (m *Manager) delete(name string) {
	// Not the session's context: that one is usually over by now.
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	err := m.client.CoreV1().Pods(m.namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		slog.Error("Failed to delete terminal pod, it stops at its deadline", "pod", name, "error", err)
	}
}

// StartCleanup removes the pods that ended without their session, for example
// because Chihiro was restarted. Kubernetes stops them at their deadline.
func (m *Manager) StartCleanup(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(cleanupPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			pods, err := m.client.CoreV1().Pods(m.namespace).List(ctx, metav1.ListOptions{LabelSelector: appLabel + "=" + appName})
			if err != nil {
				slog.Warn("Could not list terminal pods for cleanup", "error", err)
				continue
			}
			for i := range pods.Items {
				if finished(&pods.Items[i]) {
					m.delete(pods.Items[i].Name)
				}
			}
		}
	}()
}

func finished(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

func userHash(sub string) string {
	sum := sha256.Sum256([]byte(sub))
	return hex.EncodeToString(sum[:16])
}

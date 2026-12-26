package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Bealvio/chihiro/internal/terminal/handshake"
)

const (
	accessTimeout  = 5 * time.Second
	accessCacheTTL = time.Minute
)

// AccessChecker asks a cluster, with the user's own token, whether that user
// may do anything there. The answer is the cluster's: Chihiro grants nothing.
type AccessChecker struct {
	mutex   sync.Mutex
	answers map[[sha256.Size]byte]accessAnswer
}

type accessAnswer struct {
	allowed bool
	until   time.Time
}

func NewAccessChecker() *AccessChecker {
	return &AccessChecker{answers: make(map[[sha256.Size]byte]accessAnswer)}
}

// Allowed reports whether the cluster gives the token's owner any right beyond
// what every signed-in user has. Answers are kept for a minute; failures to
// ask are not kept.
func (a *AccessChecker) Allowed(ctx context.Context, conn *handshake.Connection) (bool, error) {
	key := sha256.Sum256([]byte(conn.Server + "\x00" + conn.Token))
	now := time.Now()

	a.mutex.Lock()
	for k, answer := range a.answers {
		if now.After(answer.until) {
			delete(a.answers, k)
		}
	}
	answer, known := a.answers[key]
	a.mutex.Unlock()
	if known {
		return answer.allowed, nil
	}

	allowed, err := askCluster(ctx, conn)
	if err != nil {
		return false, err
	}
	a.mutex.Lock()
	a.answers[key] = accessAnswer{allowed: allowed, until: now.Add(accessCacheTTL)}
	a.mutex.Unlock()
	return allowed, nil
}

func askCluster(ctx context.Context, conn *handshake.Connection) (bool, error) {
	ca, err := base64.StdEncoding.DecodeString(conn.CAData)
	if err != nil {
		return false, fmt.Errorf("unreadable cluster CA: %w", err)
	}
	client, err := kubernetes.NewForConfig(&rest.Config{
		Host:            conn.Server,
		BearerToken:     conn.Token,
		TLSClientConfig: rest.TLSClientConfig{CAData: ca},
		Timeout:         accessTimeout,
	})
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, accessTimeout)
	defer cancel()
	review, err := client.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx, &authorizationv1.SelfSubjectRulesReview{
		Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: "default"},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return hasOwnRights(review.Status.ResourceRules), nil
}

// hasOwnRights ignores the self-review rules every authenticated user holds
// (system:basic-user).
func hasOwnRights(rules []authorizationv1.ResourceRule) bool {
	return slices.ContainsFunc(rules, func(rule authorizationv1.ResourceRule) bool {
		return slices.ContainsFunc(rule.APIGroups, func(group string) bool {
			return group != "authorization.k8s.io" && group != "authentication.k8s.io"
		})
	})
}

// TokenExpiry reads the expiry of a token without verifying it: the clusters do
// that. Only used to stop a session once its token is of no use.
func TokenExpiry(token string) (time.Time, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, fmt.Errorf("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, fmt.Errorf("not a JWT")
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp == 0 {
		return time.Time{}, fmt.Errorf("no expiry in the token")
	}
	return time.Unix(claims.Exp, 0), nil
}

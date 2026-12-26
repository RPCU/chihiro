package watcher

import (
	"context"
	"log/slog"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// WarnAboutExcessRights asks Kubernetes what Chihiro's own account may do and
// warns about the rights that would make a break-in much worse.
func WarnAboutExcessRights(ctx context.Context, config *rest.Config, writesWithOwnAccount bool) {
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		slog.Warn("Could not check Chihiro's own rights", "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	excess := excessRights(ctx, client, writesWithOwnAccount)
	if len(excess) == 0 {
		slog.Info("Chihiro's own account has no excess rights")
		return
	}
	slog.Warn("Chihiro's own account can do more than it needs: remove these rights", "excess", excess)
}

func excessRights(ctx context.Context, client kubernetes.Interface, writesWithOwnAccount bool) []string {
	unneeded := []authorizationv1.ResourceAttributes{
		{Verb: "get", Resource: "secrets"},
		{Verb: "list", Resource: "secrets"},
		{Verb: "create", Resource: "pods"},
		{Verb: "create", Resource: "pods", Subresource: "exec"},
		{Verb: "impersonate", Resource: "users"},
		{Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "clusterrolebindings"},
	}
	if !writesWithOwnAccount {
		for _, verb := range []string{"create", "update", "patch", "delete"} {
			unneeded = append(unneeded, authorizationv1.ResourceAttributes{Verb: verb, Group: "cluster.x-k8s.io", Resource: "clusters"})
		}
	}
	var excess []string
	for i := range unneeded {
		review, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &unneeded[i]}, // no namespace: in all of them
		}, metav1.CreateOptions{})
		if err != nil {
			slog.Warn("Could not check one of Chihiro's own rights", "verb", unneeded[i].Verb, "resource", unneeded[i].Resource, "error", err)
			continue
		}
		if review.Status.Allowed {
			name := unneeded[i].Verb + " " + unneeded[i].Resource
			if unneeded[i].Subresource != "" {
				name += "/" + unneeded[i].Subresource
			}
			excess = append(excess, name)
		}
	}
	return excess
}

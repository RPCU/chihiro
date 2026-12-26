package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"
)

// whoami says who the cluster takes the user for. Both answers are the
// cluster's own, never what Chihiro believes.
func whoami(kubeconfig *os.File) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := command(ctx, []string{"kubectl", "auth", "whoami", "-o", "json"}, kubeconfig).Output()
	if err != nil {
		return "The cluster did not say who you are.\n"
	}
	// can-i exits with 1 for "no": only its answer matters.
	admin, _ := command(ctx, []string{"kubectl", "auth", "can-i", "*", "*", "--all-namespaces"}, kubeconfig).Output()
	return describeIdentity(out, strings.TrimSpace(string(admin)))
}

func describeIdentity(review []byte, everything string) string {
	var answer struct {
		Status struct {
			UserInfo struct {
				Username string   `json:"username"`
				Groups   []string `json:"groups"`
			} `json:"userInfo"`
		} `json:"status"`
	}
	if err := json.Unmarshal(review, &answer); err != nil || answer.Status.UserInfo.Username == "" {
		return "The cluster did not say who you are.\n"
	}
	who := answer.Status.UserInfo
	rights := "unknown"
	switch everything {
	case "yes":
		rights = "\x1b[33meverything, you are a full administrator here\x1b[0m"
	case "no":
		rights = "limited, list them with: kubectl auth can-i --list"
	}
	return "Cluster user: " + who.Username + "\n" +
		"Groups:       " + strings.Join(who.Groups, ", ") + "\n" +
		"Rights:       " + rights + "\n"
}

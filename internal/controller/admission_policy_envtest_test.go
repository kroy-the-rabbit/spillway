package controller

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// Runs the shipped example against a real API server, as impersonated users.
func TestExampleAdmissionPolicyEnvtest(t *testing.T) {
	cfg := startCRDEnvtest(t)
	ctx := t.Context()
	admin, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	create := func(obj client.Object) {
		t.Helper()
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
		}
	}

	body, err := os.ReadFile(filepath.Join("..", "..", "examples", "admission-policies", "restrict-replication.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	strict := client.WithFieldValidation(admin, metav1.FieldValidationStrict)
	for _, doc := range bytes.Split(body, []byte("\n---\n")) {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(doc, &obj.Object); err != nil {
			t.Fatal(err)
		}
		if err := strict.Create(ctx, obj); err != nil {
			t.Fatalf("apply %s: %v", obj.GetName(), err)
		}
	}

	const controller = "system:serviceaccount:spillway-system:spillway"
	create(&rbacv1.ClusterRole{ObjectMeta: objectMeta("editor"), Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"secrets", "configmaps"}, Verbs: []string{"*"},
	}}})
	bind := func(ns, user, role string) {
		create(&rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: user[strings.LastIndex(user, ":")+1:] + "-" + role},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
		})
	}
	for _, ns := range []string{"team-a", "team-b"} {
		create(&corev1.Namespace{ObjectMeta: objectMeta(ns)})
		for _, user := range []string{"dev", "source", "admin", controller} {
			bind(ns, user, "editor")
		}
	}
	bind("team-a", "source", "spillway-source")
	bind("team-a", "admin", "spillway-source-admin")

	clients := map[string]client.Client{}
	for _, user := range []string{"dev", "source", "admin", controller} {
		as := rest.CopyConfig(cfg)
		as.Impersonate = rest.ImpersonationConfig{UserName: user}
		if clients[user], err = client.New(as, client.Options{}); err != nil {
			t.Fatal(err)
		}
	}
	count := 0
	try := func(ctx context.Context, user, ns string, ann map[string]string) error {
		count++
		meta := metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("s-%d", count), Annotations: ann}
		if count%2 == 0 {
			return clients[user].Create(ctx, &corev1.ConfigMap{ObjectMeta: meta})
		}
		return clients[user].Create(ctx, &corev1.Secret{ObjectMeta: meta})
	}
	to := func(v string) map[string]string { return map[string]string{AnnotationReplicateTo: v} }
	matching := func(v string) map[string]string { return map[string]string{AnnotationReplicateToMatching: v} }

	// The API server loads new policies and bindings asynchronously.
	if err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		return try(ctx, "dev", "team-a", to("team-b")) != nil && try(ctx, "source", "team-a", to("team-b")) == nil &&
			try(ctx, "admin", "team-a", to("all")) == nil, nil
	}); err != nil {
		t.Fatalf("policy never became active: %v", err)
	}

	adopt := map[string]string{AnnotationReplicateTo: "team-b", AnnotationForceAdopt: "true"}
	for _, test := range []struct {
		user, ns string
		ann      map[string]string
		allow    bool
	}{
		{"dev", "team-a", nil, true},
		{"dev", "team-a", map[string]string{"example.com/note": "x"}, true},
		{"dev", "team-a", to("team-b"), false},
		{"dev", "team-a", matching("env=prod"), false},
		{"source", "team-a", to("team-b, team-c"), true},
		{"source", "team-b", to("team-a"), false}, // role bound in team-a only
		{"source", "team-a", to("all"), false},
		{"source", "team-a", to(" all "), false},
		{"source", "team-a", to("*"), false},
		{"source", "team-a", to("team-*"), false},
		{"source", "team-a", to("team-b,all"), false},
		{"source", "team-a", to("team-b, *"), false},
		{"source", "team-a", matching("env=prod"), false},
		{"source", "team-a", matching(" "), false},
		{"source", "team-a", adopt, false},
		{"admin", "team-a", to("all"), true},
		{"admin", "team-a", matching("env=prod"), true},
		{"admin", "team-a", adopt, true},
		{controller, "team-b", to("all"), true},
	} {
		err := try(ctx, test.user, test.ns, test.ann)
		if (err == nil) != test.allow {
			t.Errorf("%s in %s with %v: allow=%v, got %v", test.user, test.ns, test.ann, test.allow, err)
		}
		if err != nil && !strings.Contains(err.Error(), "replications.spillway.kroy.io") {
			t.Errorf("denied for another reason: %v", err)
		}
	}

	// Adding a target to an existing object is an UPDATE.
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "existing"}}
	if err := clients["dev"].Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	cm.Annotations = to("team-b")
	if err := clients["dev"].Update(ctx, cm); err == nil {
		t.Error("dev added a replication target through an update")
	}
}

package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestTargetSelectorMatches(t *testing.T) {
	sel := parseTargetSelector("team-*,sandbox,all")
	if sel.empty() {
		t.Fatalf("selector should not be empty")
	}
	for _, ns := range []string{"team-a", "sandbox", "prod"} {
		if !sel.matchesNamespace(ns) {
			t.Fatalf("expected selector to match %q", ns)
		}
	}
}

func TestResolveTargetNamespaces_DefaultProtectedAndExclude(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: objectMeta("source")},
		&corev1.Namespace{ObjectMeta: objectMeta("team-a")},
		&corev1.Namespace{ObjectMeta: objectMeta("team-dev")},
		&corev1.Namespace{ObjectMeta: objectMeta("kube-system")},
	).Build()

	include := parseTargetSelector("all")
	exclude := parseTargetSelector("team-dev")

	got, err := resolveTargetNamespaces(context.Background(), c, include, exclude, nil, "Secret", "source", "", Options{})
	if err != nil {
		t.Fatalf("resolve targets: %v", err)
	}

	want := []string{"team-a"}
	if len(got) != len(want) {
		t.Fatalf("unexpected targets: got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("unexpected targets: got=%v want=%v", got, want)
		}
	}
}

func TestResolveTargetNamespaces_ExplicitKubeSystemOverride(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: objectMeta("source")},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", Annotations: map[string]string{AnnotationAcceptFrom: "*"}}},
	).Build()

	got, err := resolveTargetNamespaces(context.Background(), c, parseTargetSelector("kube-* , kube-system"), targetSelector{}, nil, "Secret", "source", "", Options{})
	if err != nil {
		t.Fatalf("resolve targets: %v", err)
	}
	if len(got) != 1 || got[0] != "kube-system" {
		t.Fatalf("expected explicit kube-system include override, got=%v", got)
	}
}

func TestResolveTargetNamespaces_LabelSelector(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: objectMeta("source")},
		&corev1.Namespace{ObjectMeta: objectMetaLabels("team-platform", map[string]string{"team": "platform"})},
		&corev1.Namespace{ObjectMeta: objectMeta("team-other")},
	).Build()

	sel, err := labels.Parse("team=platform")
	if err != nil {
		t.Fatalf("parse label selector: %v", err)
	}

	got, err := resolveTargetNamespaces(context.Background(), c, targetSelector{}, targetSelector{}, sel, "Secret", "source", "", Options{})
	if err != nil {
		t.Fatalf("resolve targets: %v", err)
	}
	if len(got) != 1 || got[0] != "team-platform" {
		t.Fatalf("expected [team-platform], got=%v", got)
	}
}

func TestResolveTargetNamespaces_LabelSelectorWithExclude(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: objectMeta("source")},
		&corev1.Namespace{ObjectMeta: objectMetaLabels("team-a", map[string]string{"team": "platform"})},
		&corev1.Namespace{ObjectMeta: objectMetaLabels("team-b", map[string]string{"team": "platform"})},
	).Build()

	sel, err := labels.Parse("team=platform")
	if err != nil {
		t.Fatalf("parse label selector: %v", err)
	}
	exclude := parseTargetSelector("team-b")

	got, err := resolveTargetNamespaces(context.Background(), c, targetSelector{}, exclude, sel, "Secret", "source", "", Options{})
	if err != nil {
		t.Fatalf("resolve targets: %v", err)
	}
	if len(got) != 1 || got[0] != "team-a" {
		t.Fatalf("expected [team-a], got=%v", got)
	}
}

func TestResolveTargetNamespaces_LabelAndNameUnion(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: objectMeta("source")},
		&corev1.Namespace{ObjectMeta: objectMetaLabels("team-a", map[string]string{"team": "platform"})},
		&corev1.Namespace{ObjectMeta: objectMeta("explicit-ns")},
		&corev1.Namespace{ObjectMeta: objectMeta("unrelated")},
	).Build()

	sel, err := labels.Parse("team=platform")
	if err != nil {
		t.Fatalf("parse label selector: %v", err)
	}
	include := parseTargetSelector("explicit-ns")

	got, err := resolveTargetNamespaces(context.Background(), c, include, targetSelector{}, sel, "Secret", "source", "", Options{})
	if err != nil {
		t.Fatalf("resolve targets: %v", err)
	}
	want := []string{"explicit-ns", "team-a"}
	if len(got) != len(want) {
		t.Fatalf("expected %v, got=%v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got=%v", want, got)
		}
	}
}

func TestResolveTargetNamespaces_LabelSelectorKubeSystemWithConsent(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: objectMeta("source")},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:        "kube-system",
			Labels:      map[string]string{"spillway-target": "yes"},
			Annotations: map[string]string{AnnotationAcceptFrom: "Secret/source/*"},
		}},
	).Build()

	sel, err := labels.Parse("spillway-target=yes")
	if err != nil {
		t.Fatalf("parse label selector: %v", err)
	}

	got, err := resolveTargetNamespaces(context.Background(), c, targetSelector{}, targetSelector{}, sel, "Secret", "source", "", Options{})
	if err != nil {
		t.Fatalf("resolve targets: %v", err)
	}
	if len(got) != 1 || got[0] != "kube-system" {
		t.Fatalf("expected label match with consent to include kube-system, got=%v", got)
	}
}

func TestListMatchingSelector_InvalidReturnsError(t *testing.T) {
	obj := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				AnnotationReplicateToMatching: "!!!invalid!!!",
			},
		},
	}
	_, err := listMatchingSelector(obj)
	if err == nil {
		t.Fatal("expected error for invalid label selector, got nil")
	}
}

func TestSourceFromValue(t *testing.T) {
	got := sourceFromValue("Secret", "platform", "api-token")
	if got != "Secret/platform/api-token" {
		t.Fatalf("unexpected source-from value: %q", got)
	}
}

func TestSourceRequestsFromManagedReplica(t *testing.T) {
	reqs := sourceRequestsFromManagedReplica(logr.Discard(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "copy",
			Namespace: "team-a",
			Annotations: map[string]string{
				AnnotationManagedBy:  ManagedByValue,
				AnnotationSourceFrom: "Secret/platform/shared-token",
			},
		},
	}, "Secret", "test")

	if len(reqs) != 1 {
		t.Fatalf("expected 1 request, got %d", len(reqs))
	}
	if reqs[0].Namespace != "platform" || reqs[0].Name != "shared-token" {
		t.Fatalf("unexpected request: %+v", reqs[0].NamespacedName)
	}
}

func TestSourceRequestsFromManagedReplica_NilOrMalformed(t *testing.T) {
	if reqs := sourceRequestsFromManagedReplica(logr.Discard(), nil, "Secret", "test"); len(reqs) != 0 {
		t.Fatalf("expected no requests for nil object, got %d", len(reqs))
	}

	if reqs := sourceRequestsFromManagedReplica(logr.Discard(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				AnnotationManagedBy:  ManagedByValue,
				AnnotationSourceFrom: "bad-format",
			},
		},
	}, "Secret", "test"); len(reqs) != 0 {
		t.Fatalf("expected no requests for malformed source annotation, got %d", len(reqs))
	}
}

func TestNamespaceChangeAffectsSource_NameSelector(t *testing.T) {
	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared",
			Namespace: "platform",
			Annotations: map[string]string{
				AnnotationReplicateTo: "team-*",
			},
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}

	got, err := namespaceChangeAffectsSource(src, ns, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !got {
		t.Fatal("expected namespace change to affect source")
	}
}

func TestNamespaceEventPredicate_UpdateOnAnnotationChange(t *testing.T) {
	p := namespaceEventPredicate()
	oldNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "team-a",
			Labels:      map[string]string{"env": "prod"},
			Annotations: map[string]string{"spillway.kroy.io/accept-from": "Secret/platform/*"},
		},
	}
	newNS := oldNS.DeepCopy()
	newNS.Annotations[AnnotationAcceptFrom] = "ConfigMap/platform/app-config"

	if !p.Update(event.UpdateEvent{ObjectOld: oldNS, ObjectNew: newNS}) {
		t.Fatal("expected namespace annotation change to trigger reconcile")
	}
}

func TestNamespaceChangeAffectsSource_LabelSelectorAndExclude(t *testing.T) {
	src := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-config",
			Namespace: "platform",
			Annotations: map[string]string{
				AnnotationReplicateToMatching: "team=platform",
				AnnotationExcludeNS:           "team-b",
			},
		},
	}

	matchNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "team-a",
			Labels: map[string]string{"team": "platform"},
		},
	}
	excludedNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "team-b",
			Labels: map[string]string{"team": "platform"},
		},
	}

	got, err := namespaceChangeAffectsSource(src, matchNS, nil)
	if err != nil {
		t.Fatalf("unexpected error for match namespace: %v", err)
	}
	if !got {
		t.Fatal("expected label-matching namespace to affect source")
	}

	got, err = namespaceChangeAffectsSource(src, excludedNS, nil)
	if err != nil {
		t.Fatalf("unexpected error for excluded namespace: %v", err)
	}
	if got {
		t.Fatal("expected excluded namespace to not affect source")
	}
}

func TestNamespaceChangeAffectsSource_ProtectedNamespaceRequiresExplicitOrLabelMatch(t *testing.T) {
	srcWildcard := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared",
			Namespace: "platform",
			Annotations: map[string]string{
				AnnotationReplicateTo: "kube-*",
			},
		},
	}
	srcExplicit := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared",
			Namespace: "platform",
			Annotations: map[string]string{
				AnnotationReplicateTo: "kube-*,kube-system",
			},
		},
	}
	srcLabel := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared",
			Namespace: "platform",
			Annotations: map[string]string{
				AnnotationReplicateToMatching: "spillway-target=yes",
			},
		},
	}
	kubeSystem := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "kube-system",
			Labels: map[string]string{"spillway-target": "yes"},
		},
	}

	got, err := namespaceChangeAffectsSource(srcWildcard, kubeSystem, nil)
	if err != nil {
		t.Fatalf("unexpected error for wildcard source: %v", err)
	}
	if got {
		t.Fatal("expected kube-system to be protected from wildcard-only targeting")
	}

	got, err = namespaceChangeAffectsSource(srcExplicit, kubeSystem, nil)
	if err != nil {
		t.Fatalf("unexpected error for explicit source: %v", err)
	}
	if !got {
		t.Fatal("expected explicit kube-system targeting to bypass protection")
	}

	got, err = namespaceChangeAffectsSource(srcLabel, kubeSystem, nil)
	if err != nil {
		t.Fatalf("unexpected error for label source: %v", err)
	}
	if !got {
		t.Fatal("expected label match with consent to include kube-system")
	}
}

func TestNamespaceChangeAffectsSource_InvalidSelectorReturnsError(t *testing.T) {
	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared",
			Namespace: "platform",
			Annotations: map[string]string{
				AnnotationReplicateToMatching: "!!!invalid!!!",
			},
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}

	if _, err := namespaceChangeAffectsSource(src, ns, nil); err == nil {
		t.Fatal("expected invalid selector error, got nil")
	}
}

func objectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name}
}

func objectMetaLabels(name string, lbls map[string]string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Labels: lbls}
}

func TestEmptyIncludeFilterCopiesNothing(t *testing.T) {
	for _, filter := range []keyFilter{
		parseKeyFilter(&metav1.ObjectMeta{Annotations: map[string]string{AnnotationIncludeKeys: " , "}}),
		parseKeyFilter(&metav1.ObjectMeta{Annotations: map[string]string{AnnotationIncludeKeys: ""}}),
		keyFilterFromLists([]string{" "}, nil),
	} {
		if len(filter.applyBytes(map[string][]byte{"private": []byte("value")})) != 0 ||
			len(filter.applyString(map[string]string{"private": "value"})) != 0 {
			t.Error("blank allowlist copied data")
		}
	}
}

func TestProjectTypedSecretData(t *testing.T) {
	for _, tc := range []struct {
		kind corev1.SecretType
		key  string
	}{
		{corev1.SecretTypeSSHAuth, corev1.SSHAuthPrivateKey},
		{corev1.SecretTypeBasicAuth, corev1.BasicAuthUsernameKey},
		{corev1.SecretTypeBasicAuth, corev1.BasicAuthPasswordKey},
		{corev1.SecretTypeDockercfg, corev1.DockerConfigKey},
		{corev1.SecretTypeDockerConfigJson, corev1.DockerConfigJsonKey},
	} {
		data := map[string][]byte{tc.key: []byte("{}"), "extra": []byte("other")}
		if got, _ := projectSecretData(tc.kind, data, keyFilterFromLists([]string{tc.key}, nil)); got != tc.kind {
			t.Errorf("%s projected with %s: got %s", tc.kind, tc.key, got)
		}
		if got, _ := projectSecretData(tc.kind, data, keyFilterFromLists(nil, []string{tc.key})); got != corev1.SecretTypeOpaque {
			t.Errorf("%s projected without %s: got %s", tc.kind, tc.key, got)
		}
	}
}

func TestNamespacePredicateEmptyLabelRename(t *testing.T) {
	oldNS := &corev1.Namespace{ObjectMeta: objectMetaLabels("team", map[string]string{"old": ""})}
	newNS := &corev1.Namespace{ObjectMeta: objectMetaLabels("team", map[string]string{"new": ""})}
	if !namespaceEventPredicate().Update(event.UpdateEvent{ObjectOld: oldNS, ObjectNew: newNS}) {
		t.Fatal("missed namespace label change")
	}
}

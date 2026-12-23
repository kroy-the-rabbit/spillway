package controller

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	spillwayv1 "spillway/api/v1"
)

func testProfile(namespace, name, kind string) *spillwayv1.SpillwayProfile {
	return &spillwayv1.SpillwayProfile{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: spillwayv1.SpillwayProfileSpec{
			TargetNamespaces: []string{"team-a", "team-b", "revoked"},
			Sources:          []spillwayv1.ProfileSource{{Kind: kind, Name: "shared"}},
		},
	}
}

func TestProfileSourceIndex(t *testing.T) {
	c := newProfileClient(t, testProfile("platform", "a", "Secret"), testProfile("platform", "b", "ConfigMap"),
		testProfile("other", "c", "Secret"))
	r := newProfileRec(t, c)
	src := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared"}}
	got := r.profilesForSource("Secret")(t.Context(), src)
	if len(got) != 1 || got[0] != profileReq("platform", "a") {
		t.Fatalf("unexpected requests: %v", got)
	}
	src.Name = "other"
	if got := r.profilesForSource("Secret")(t.Context(), src); len(got) > 0 {
		t.Fatalf("unrelated source enqueued %v", got)
	}
}

func TestProfileTransientFailures(t *testing.T) {
	for _, failure := range []string{"source read", "target read", "target update"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			profile := testProfile("platform", "bundle", "ConfigMap")
			replica := func(ns string) *corev1.ConfigMap {
				return &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "shared", Annotations: map[string]string{
						AnnotationManagedBy: ManagedByValue, AnnotationProfileRef: "platform/bundle",
					}},
					Data: map[string]string{"key": "old"},
				}
			}
			base := newProfileClient(t, profile,
				&corev1.Namespace{ObjectMeta: objectMeta("team-a")},
				&corev1.Namespace{ObjectMeta: objectMeta("team-b")},
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "revoked", Annotations: map[string]string{AnnotationAcceptFrom: "Secret/other/*"}}},
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared"}, Data: map[string]string{"key": "new"}},
				replica("team-a"), replica("team-b"), replica("revoked"), replica("removed"))
			injected := errors.New("unavailable")
			c := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == "shared" && ((key.Namespace == "platform" && failure == "source read") ||
						(key.Namespace == "team-a" && failure == "target read")) {
						return injected
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if obj.GetNamespace() == "team-a" && failure == "target update" {
						return injected
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			r := newProfileRec(t, c)
			req := profileReq("platform", "bundle")
			if _, err := r.Reconcile(ctx, req); !errors.Is(err, injected) {
				t.Fatalf("expected retry, got %v", err)
			}
			for _, ns := range []string{"team-a", "team-b", "revoked", "removed"} {
				var cm corev1.ConfigMap
				err := base.Get(ctx, client.ObjectKey{Namespace: ns, Name: "shared"}, &cm)
				if ns == "revoked" || ns == "removed" {
					if !apierrors.IsNotFound(err) {
						t.Errorf("%s should be cleaned up: %v", ns, err)
					}
					continue
				}
				want := "old"
				if ns == "team-b" && failure != "source read" {
					want = "new"
				}
				if err != nil || cm.Data["key"] != want {
					t.Errorf("%s: expected %s, got %v, err %v", ns, want, cm.Data, err)
				}
			}
			var updated spillwayv1.SpillwayProfile
			if err := base.Get(ctx, req.NamespacedName, &updated); err != nil {
				t.Fatal(err)
			}
			if !apimeta.IsStatusConditionFalse(updated.Status.Conditions, ProfileConditionReady) {
				t.Errorf("unexpected conditions: %+v", updated.Status.Conditions)
			}
			if failure == "source read" {
				if !apimeta.IsStatusConditionPresentAndEqual(updated.Status.Conditions, ProfileConditionSourcesAvailable, metav1.ConditionUnknown) {
					t.Errorf("unexpected source availability: %+v", updated.Status.Conditions)
				}
			} else if !slices.Equal(updated.Status.ReplicatedNamespaces, []string{"team-b"}) {
				t.Errorf("unexpected successful targets: %v", updated.Status.ReplicatedNamespaces)
			}
			r.Client = base
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			if err := base.Get(ctx, req.NamespacedName, &updated); err != nil || !slices.Equal(updated.Status.ReplicatedNamespaces, []string{"team-a", "team-b"}) {
				t.Fatalf("failed recovery: %+v, %v", updated.Status, err)
			}
		})
	}
}

func TestProfileSkipsManagedSourcesAndUnownedTargets(t *testing.T) {
	profile := testProfile("platform", "bundle", "Secret")
	managed := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared", Annotations: map[string]string{
		AnnotationManagedBy: ManagedByValue, AnnotationSourceFrom: "Secret/other/shared",
	}}}
	unmanaged := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "shared", Annotations: map[string]string{
		AnnotationProfileRef: "platform/bundle",
	}}}
	c := newProfileClient(t, profile, managed, unmanaged, &corev1.Namespace{ObjectMeta: objectMeta("team-a")})
	r := newProfileRec(t, c)
	if _, err := r.Reconcile(t.Context(), profileReq("platform", "bundle")); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "team-a", Name: "shared"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("managed replica used as source: %v", err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(unmanaged), &corev1.Secret{}); err != nil {
		t.Fatalf("unmanaged object deleted: %v", err)
	}
}

func TestProfileStatusUpdateRetriesAndSkipsNoOp(t *testing.T) {
	base := newProfileClient(t, testProfile("platform", "bundle", "Secret"))
	writes := 0
	injected := errors.New("status conflict")
	c := interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			writes++
			if writes == 1 {
				return injected
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	r := newProfileRec(t, c)
	for _, want := range []error{injected, nil, nil} {
		if _, err := r.Reconcile(t.Context(), profileReq("platform", "bundle")); !errors.Is(err, want) {
			t.Fatalf("expected %v, got %v", want, err)
		}
	}
	if writes != 2 {
		t.Fatalf("expected two writes, got %d", writes)
	}
}

func TestProfilePredicate(t *testing.T) {
	p := profilePredicate()
	old := testProfile("platform", "bundle", "Secret")
	old.ResourceVersion = "1"
	old.Finalizers = []string{FinalizerName}
	next := old.DeepCopy()
	next.ResourceVersion = "2"
	next.Status.ReplicatedNamespaces = []string{"team-a"}
	update := func() bool { return p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: next}) }
	if update() {
		t.Error("status update triggered redundant reconcile")
	}
	next.Generation++
	if !update() {
		t.Error("spec change ignored")
	}
	next.Generation = old.Generation
	now := metav1.Now()
	next.DeletionTimestamp = &now
	if !update() {
		t.Error("deletion ignored")
	}
	next = old.DeepCopy()
	if !update() {
		t.Error("informer resync ignored")
	}
}

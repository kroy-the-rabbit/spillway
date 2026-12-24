package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func ttlSecret() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "shared", Namespace: "platform",
		Finalizers:  []string{FinalizerName},
		Annotations: map[string]string{AnnotationReplicateTo: "team", AnnotationReplicaTTL: "1m"},
	}}
}

func expiredSecret() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "shared", Namespace: "team",
		Annotations: map[string]string{
			AnnotationManagedBy:  ManagedByValue,
			AnnotationSourceFrom: "Secret/platform/shared",
			AnnotationExpiresAt:  time.Now().Add(-time.Hour).Format(time.RFC3339),
		},
	}}
}

func TestTTLRequeuesAtExpiry(t *testing.T) {
	for _, interval := range []time.Duration{0, time.Hour, time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			src := ttlSecret()
			c, _ := newSecretSmokeClient(t, src, &corev1.Namespace{ObjectMeta: objectMeta("team")})
			r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10), SelfHealInterval: interval}
			for range 2 {
				res, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name))
				if err != nil {
					t.Fatal(err)
				}
				want := time.Minute + replicaTTLGracePeriod
				if interval > 0 {
					want = min(want, interval)
				}
				if res.RequeueAfter <= 0 || res.RequeueAfter > want || res.RequeueAfter < want-time.Second {
					t.Fatalf("expected requeue near %s, got %s", want, res.RequeueAfter)
				}
			}
		})
	}
}

func TestTTLSourceConflictPreservesExpiry(t *testing.T) {
	ctx := t.Context()
	src, replica := ttlSecret(), expiredSecret()
	base, _ := newSecretSmokeClient(t, src, replica, &corev1.Namespace{ObjectMeta: objectMeta("team")})
	injected := errors.New("source conflict")
	c := interceptor.NewClient(base, interceptor.Funcs{
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return injected },
	})
	r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
	req := profileReq(src.Namespace, src.Name)
	if _, err := r.Reconcile(ctx, req); !errors.Is(err, injected) {
		t.Fatalf("expected retry, got %v", err)
	}
	if err := base.Get(ctx, client.ObjectKeyFromObject(replica), &corev1.Secret{}); err != nil {
		t.Fatalf("lost expiry before recording it: %v", err)
	}
	r.Client = base
	for range 2 {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatal(err)
		}
		if err := base.Get(ctx, client.ObjectKeyFromObject(replica), &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expired replica present: %v", err)
		}
	}
	if err := base.Get(ctx, req.NamespacedName, src); err != nil || src.Annotations[AnnotationExpiredNamespaces] != "team" {
		t.Fatalf("expiry not persisted: %v %v", src.Annotations, err)
	}
}

func TestForceAdoptCannotTakeOtherReplicasOrTheirExpiry(t *testing.T) {
	for _, mode := range []string{"profile", "annotation", "source"} {
		t.Run(mode, func(t *testing.T) {
			src, other := ttlSecret(), expiredSecret()
			src.Annotations[AnnotationForceAdopt] = "true"
			other.Annotations[AnnotationSourceFrom] = "Secret/other/shared"
			switch mode {
			case "profile":
				delete(other.Annotations, AnnotationSourceFrom)
				other.Annotations[AnnotationProfileRef] = "other/bundle"
			case "source":
				other.Annotations = map[string]string{AnnotationReplicateTo: "other"}
			}
			other.Data = map[string][]byte{"key": []byte("existing")}
			c, _ := newSecretSmokeClient(t, src, other, &corev1.Namespace{ObjectMeta: objectMeta("team")})
			r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10), Opts: Options{AllowForceAdopt: true}}
			if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(src), src); err != nil || src.Annotations[AnnotationExpiredNamespaces] != "" {
				t.Fatalf("foreign expiry claimed: %v, %v", src.Annotations, err)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(other), other); err != nil || string(other.Data["key"]) != "existing" {
				t.Fatalf("foreign object changed: %v", err)
			}
		})
	}
}

func TestInvalidSelectorCannotStrandFinalizer(t *testing.T) {
	src, replica := ttlSecret(), expiredSecret()
	now := metav1.Now()
	src.DeletionTimestamp = &now
	src.Annotations[AnnotationReplicateToMatching] = "bad in ("
	c, _ := newSecretSmokeClient(t, src, replica)
	r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
	if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []*corev1.Secret{src, replica} {
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Errorf("expected %s/%s removed: %v", obj.Namespace, obj.Name, err)
		}
	}
}

func TestSafeDeleteRejectsStaleReplica(t *testing.T) {
	ctx := t.Context()
	replica := expiredSecret()
	c, _ := newSecretSmokeClient(t, replica)
	if err := c.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
		t.Fatal(err)
	}
	stale := replica.DeepCopy()
	replica.Annotations = nil
	if err := c.Update(ctx, replica); err != nil {
		t.Fatal(err)
	}
	if err := safeDelete(ctx, c, stale); !apierrors.IsConflict(err) {
		t.Fatalf("expected delete conflict: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil {
		t.Fatal(err)
	}
}

// A replacement deletes the replica that carries the deadline. If the create
// fails, retries must restore that deadline instead of starting a new TTL.
func TestFailedReplacementKeepsExpiry(t *testing.T) {
	for _, test := range []struct {
		name    string
		left    time.Duration
		elapsed bool
	}{
		{"deadline ahead", 30 * time.Second, false},
		{"deadline passes before retry", -replicaTTLGracePeriod + time.Second, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			src, replica := ttlSecret(), expiredSecret()
			src.Type, src.Data = corev1.SecretTypeOpaque, map[string][]byte{"public": []byte("fixture")}
			replica.Type, replica.Data = corev1.SecretTypeBasicAuth, map[string][]byte{"username": []byte("fixture")}
			deadline := time.Now().Add(test.left).UTC()
			replica.Annotations[AnnotationExpiresAt] = deadline.Format(time.RFC3339Nano)
			base, _ := newSecretSmokeClient(t, src, replica, &corev1.Namespace{ObjectMeta: objectMeta("team")})
			injected := errors.New("create rejected")
			r := &SecretReconciler{Recorder: events.NewFakeRecorder(20), Client: interceptor.NewClient(base, interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return injected },
			})}
			req := profileReq(src.Namespace, src.Name)
			for range 2 {
				if _, err := r.Reconcile(ctx, req); !errors.Is(err, injected) {
					t.Fatalf("expected retry, got %v", err)
				}
				if err := base.Get(ctx, req.NamespacedName, src); err != nil || !parseReplacementExpiry(src)["team"].Equal(deadline) {
					t.Fatalf("deadline not saved: %v %v", src.Annotations, err)
				}
			}
			if test.elapsed {
				time.Sleep(time.Until(deadline.Add(replicaTTLGracePeriod)) + 10*time.Millisecond)
			}
			r.Client = base
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatal(err)
			}
			if err := base.Get(ctx, req.NamespacedName, src); err != nil || src.Annotations[AnnotationReplacementExpiry] != "" {
				t.Fatalf("saved deadline not cleared: %v %v", src.Annotations, err)
			}
			err := base.Get(ctx, client.ObjectKeyFromObject(replica), replica)
			if test.elapsed {
				if !apierrors.IsNotFound(err) || src.Annotations[AnnotationExpiredNamespaces] != "team" {
					t.Fatalf("expired replica returned: %v %v", src.Annotations, err)
				}
				return
			}
			if err != nil || replica.Annotations[AnnotationExpiresAt] != deadline.Format(time.RFC3339Nano) || replica.Type != corev1.SecretTypeOpaque {
				t.Fatalf("deadline not restored: %v %v", replica.Annotations, err)
			}
			if replica.Annotations[AnnotationReplacementExpiry] != "" {
				t.Fatal("source bookkeeping copied to replica")
			}
		})
	}
}

func TestReplacementWaitsForSavedExpiry(t *testing.T) {
	ctx := t.Context()
	src, replica := ttlSecret(), expiredSecret()
	src.Type, replica.Type = corev1.SecretTypeOpaque, corev1.SecretTypeBasicAuth
	replica.Annotations[AnnotationExpiresAt] = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
	base, _ := newSecretSmokeClient(t, src, replica, &corev1.Namespace{ObjectMeta: objectMeta("team")})
	injected := errors.New("source conflict")
	r := &SecretReconciler{Recorder: events.NewFakeRecorder(10), Client: interceptor.NewClient(base, interceptor.Funcs{
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return injected },
	})}
	if _, err := r.Reconcile(ctx, profileReq(src.Namespace, src.Name)); !errors.Is(err, injected) {
		t.Fatalf("expected retry, got %v", err)
	}
	if err := base.Get(ctx, client.ObjectKeyFromObject(replica), replica); err != nil || replica.Type != corev1.SecretTypeBasicAuth {
		t.Fatalf("replica deleted before its deadline was saved: %v", err)
	}
}

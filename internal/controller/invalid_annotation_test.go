package controller

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spillwayv1 "spillway/api/v1"
)

func expectEvent(t *testing.T, r *events.FakeRecorder, reason string) {
	t.Helper()
	select {
	case got := <-r.Events:
		if !strings.Contains(got, reason) {
			t.Fatalf("expected %s event, got %q", reason, got)
		}
	default:
		t.Fatalf("no %s event", reason)
	}
}

func TestInvalidAnnotationsPauseReplication(t *testing.T) {
	for _, test := range []struct{ name, key, value, reason string }{
		{"days ttl", AnnotationReplicaTTL, "7d", "InvalidTTL"},
		{"zero ttl", AnnotationReplicaTTL, "0s", "InvalidTTL"},
		{"negative ttl", AnnotationReplicaTTL, "-1h", "InvalidTTL"},
		{"blank ttl", AnnotationReplicaTTL, " ", "InvalidTTL"},
		{"question mark", AnnotationExcludeNS, "ok, team-?", "InvalidExclude"},
		{"brackets", AnnotationExcludeNS, "team-[b*", "InvalidExclude"},
		{"upper case", AnnotationExcludeNS, "ALL", "InvalidExclude"},
		{"selector", AnnotationReplicateToMatching, "bad in (", "InvalidSelector"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			src := ttlSecret()
			src.Annotations[AnnotationReplicateTo] = "live,expired,new,refused"
			src.Annotations[test.key] = test.value
			src.Data = map[string][]byte{"key": []byte("changed")}
			replica := func(ns string, left time.Duration) *corev1.Secret {
				r := expiredSecret()
				r.Namespace = ns
				r.Annotations[AnnotationExpiresAt] = time.Now().Add(left).Format(time.RFC3339)
				r.Data = map[string][]byte{"key": []byte("old")}
				return r
			}
			live, expired, revoked, refused := replica("live", time.Hour), replica("expired", -time.Hour), replica("revoked", time.Hour), replica("refused", time.Hour)
			c, _ := newSecretSmokeClient(t, src, live, expired, revoked, refused,
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "refused", Annotations: map[string]string{AnnotationAcceptFrom: ""}}},
				&corev1.Namespace{ObjectMeta: objectMeta("live")}, &corev1.Namespace{ObjectMeta: objectMeta("expired")},
				&corev1.Namespace{ObjectMeta: objectMeta("new")}, &corev1.Namespace{ObjectMeta: objectMeta("revoked")})
			recorder := events.NewFakeRecorder(10)
			r := &SecretReconciler{Client: c, Recorder: recorder}
			res, err := r.Reconcile(ctx, profileReq(src.Namespace, src.Name))
			if err != nil {
				t.Fatal(err)
			}
			expectEvent(t, recorder, test.reason)
			if res.RequeueAfter <= 59*time.Minute || res.RequeueAfter > time.Hour+replicaTTLGracePeriod {
				t.Errorf("next expiry not scheduled: %s", res.RequeueAfter)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(live), live); err != nil || string(live.Data["key"]) != "old" {
				t.Errorf("live replica changed: %q %v", live.Data["key"], err)
			}
			if err := c.Get(ctx, client.ObjectKey{Namespace: "new", Name: src.Name}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Errorf("replica created while paused: %v", err)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(expired), expired); !apierrors.IsNotFound(err) {
				t.Errorf("expired replica kept: %v", err)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(src), src); err != nil || src.Annotations[AnnotationExpiredNamespaces] != "expired" {
				t.Errorf("expiry not recorded: %v %v", src.Annotations, err)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(refused), refused); !apierrors.IsNotFound(err) {
				t.Errorf("replica kept after consent was revoked: %v", err)
			}
			// An invalid label selector leaves the target list unknown.
			err = c.Get(ctx, client.ObjectKeyFromObject(revoked), revoked)
			if gone := apierrors.IsNotFound(err); gone != (test.key != AnnotationReplicateToMatching) {
				t.Errorf("revoked namespace: gone=%v err=%v", gone, err)
			}

			// Fixing the annotation resumes replication.
			src.Annotations[AnnotationReplicaTTL] = "1h"
			delete(src.Annotations, AnnotationExcludeNS)
			delete(src.Annotations, AnnotationReplicateToMatching)
			if err := c.Update(ctx, src); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(ctx, profileReq(src.Namespace, src.Name)); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(ctx, client.ObjectKey{Namespace: "new", Name: src.Name}, &corev1.Secret{}); err != nil {
				t.Errorf("replication did not resume: %v", err)
			}
		})
	}
}

// Revoking all targets must work even when other annotations are invalid.
func TestInvalidAnnotationsDoNotBlockRevocation(t *testing.T) {
	src, replica := ttlSecret(), expiredSecret()
	src.Annotations = map[string]string{AnnotationExcludeNS: "team-?", AnnotationReplicaTTL: "7d"}
	c, _ := newSecretSmokeClient(t, src, replica)
	r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
	if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(replica), replica); !apierrors.IsNotFound(err) {
		t.Fatalf("replica kept: %v", err)
	}
}

func TestProfileInvalidExcludePausesReplication(t *testing.T) {
	ctx := t.Context()
	src := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: "platform"}}
	profile := &spillwayv1.SpillwayProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "bundle", Namespace: "platform"},
		Spec: spillwayv1.SpillwayProfileSpec{
			TargetNamespaces: []string{"team-*"}, ExcludeNamespaces: []string{"team-?"},
			Sources: []spillwayv1.ProfileSource{{Kind: "Secret", Name: "token"}},
		},
	}
	held := func(ns string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: ns, Annotations: map[string]string{
			AnnotationManagedBy: ManagedByValue, AnnotationProfileRef: "platform/bundle",
		}}}
	}
	c := newProfileClient(t, src, profile, held("team-held"), held("team-refused"),
		&corev1.Namespace{ObjectMeta: objectMeta("team-a")}, &corev1.Namespace{ObjectMeta: objectMeta("team-held")},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-refused", Annotations: map[string]string{AnnotationAcceptFrom: ""}}})
	r := newProfileRec(t, c)
	recorder := events.NewFakeRecorder(10)
	r.Recorder = recorder
	key := client.ObjectKeyFromObject(profile)
	reconcile := func(ready metav1.ConditionStatus) {
		t.Helper()
		if _, err := r.Reconcile(ctx, profileReq(key.Namespace, key.Name)); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, key, profile); err != nil {
			t.Fatal(err)
		}
		if !apimeta.IsStatusConditionPresentAndEqual(profile.Status.Conditions, ProfileConditionReady, ready) {
			t.Fatalf("expected Ready=%s: %+v", ready, profile.Status.Conditions)
		}
	}
	reconcile(metav1.ConditionFalse)
	expectEvent(t, recorder, "InvalidExclude")
	replica := client.ObjectKey{Namespace: "team-a", Name: "token"}
	if err := c.Get(ctx, replica, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("replica created while paused: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "team-held", Name: "token"}, &corev1.Secret{}); err != nil {
		t.Fatalf("held replica removed: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "team-refused", Name: "token"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("replica kept after consent was revoked: %v", err)
	}
	profile.Spec.ExcludeNamespaces = []string{"team-z"}
	if err := c.Update(ctx, profile); err != nil {
		t.Fatal(err)
	}
	reconcile(metav1.ConditionTrue)
	if err := c.Get(ctx, replica, &corev1.Secret{}); err != nil {
		t.Fatal(err)
	}
}

func TestProtectedNamespaceNeedsConsent(t *testing.T) {
	for _, test := range []struct {
		name   string
		accept map[string]string
		to     string
		want   bool
	}{
		{"no annotation", nil, "kube-system", false},
		{"empty", map[string]string{AnnotationAcceptFrom: ""}, "kube-system", false},
		{"other source", map[string]string{AnnotationAcceptFrom: "Secret/other/*"}, "kube-system", false},
		{"matching", map[string]string{AnnotationAcceptFrom: "Secret/platform/shared"}, "kube-system", true},
		{"wildcard target with consent", map[string]string{AnnotationAcceptFrom: "*"}, "kube-*", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ns := func() *corev1.Namespace {
				return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", Annotations: test.accept}}
			}
			key := client.ObjectKey{Namespace: "kube-system", Name: "shared"}
			check := func(c client.Client) {
				t.Helper()
				if err := c.Get(t.Context(), key, &corev1.Secret{}); (err == nil) != test.want {
					t.Errorf("replica present=%v, want %v (%v)", err == nil, test.want, err)
				}
			}

			src := ttlSecret()
			src.Annotations = map[string]string{AnnotationReplicateTo: test.to}
			c, _ := newSecretSmokeClient(t, src, ns())
			r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
			if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
				t.Fatal(err)
			}
			check(c)

			profile := &spillwayv1.SpillwayProfile{
				ObjectMeta: metav1.ObjectMeta{Name: "bundle", Namespace: "platform"},
				Spec: spillwayv1.SpillwayProfileSpec{TargetNamespaces: []string{test.to},
					Sources: []spillwayv1.ProfileSource{{Kind: "Secret", Name: "shared"}}},
			}
			pc := newProfileClient(t, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "platform"}}, profile, ns())
			if _, err := newProfileRec(t, pc).Reconcile(t.Context(), profileReq("platform", "bundle")); err != nil {
				t.Fatal(err)
			}
			check(pc)
		})
	}
}

func TestEmptyAcceptFromDeniesAll(t *testing.T) {
	for _, value := range []string{"", " ", ","} {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "a", Annotations: map[string]string{AnnotationAcceptFrom: value}}}
		if checkNamespaceConsentWithKind(ns, "Secret", "platform", "x", false) {
			t.Errorf("accept-from %q accepted a source", value)
		}
	}
	if !checkNamespaceConsentWithKind(&corev1.Namespace{}, "Secret", "platform", "x", false) {
		t.Error("absent accept-from must accept by default")
	}
}

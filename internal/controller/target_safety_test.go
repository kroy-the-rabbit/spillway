package controller

import (
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestBlankMatchingSelectorSelectsNothing(t *testing.T) {
	for _, value := range []string{"", " ", "\t", "\n  "} {
		src := ttlSecret()
		src.Annotations = map[string]string{AnnotationReplicateToMatching: value}
		existing := expiredSecret()
		c, _ := newSecretSmokeClient(t, src, existing,
			&corev1.Namespace{ObjectMeta: objectMeta("team")}, &corev1.Namespace{ObjectMeta: objectMeta("default")})
		r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
		if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
			t.Fatal(err)
		}
		// The blank value counts as no targeting, so earlier replicas go too.
		for _, ns := range []string{"team", "default"} {
			if err := c.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: src.Name}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Errorf("selector %q: replica in %s (%v)", value, ns, err)
			}
		}
	}
}

func TestServiceAccountTokenIsCopiedAsOpaque(t *testing.T) {
	src := ttlSecret()
	src.Type = corev1.SecretTypeServiceAccountToken
	src.Data = map[string][]byte{"token": []byte("dummy")}
	c, _ := newSecretSmokeClient(t, src, &corev1.Namespace{ObjectMeta: objectMeta("team")})
	r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
	if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
		t.Fatal(err)
	}
	replica := &corev1.Secret{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: src.Name}, replica); err != nil {
		t.Fatal(err)
	}
	if replica.Type != corev1.SecretTypeOpaque || string(replica.Data["token"]) != "dummy" {
		t.Errorf("unexpected replica: type=%s data=%v", replica.Type, replica.Data)
	}
}

func TestTerminatingNamespacesAreNotTargeted(t *testing.T) {
	now := metav1.Now()
	terminating := func() *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team", DeletionTimestamp: &now, Finalizers: []string{"test/hold"}}}
	}
	key := client.ObjectKey{Namespace: "team", Name: "shared"}
	for _, target := range []string{"team", "te*"} {
		src := ttlSecret()
		src.Annotations = map[string]string{AnnotationReplicateTo: target}
		c, _ := newSecretSmokeClient(t, src, terminating())
		r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
		if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(t.Context(), key, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Errorf("target %q: replica created (%v)", target, err)
		}

		profile := testProfile("platform", "bundle", "Secret")
		profile.Spec.TargetNamespaces = []string{target}
		pc := newProfileClient(t, profile, terminating(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared"}})
		if _, err := newProfileRec(t, pc).Reconcile(t.Context(), profileReq("platform", "bundle")); err != nil {
			t.Fatal(err)
		}
		if err := pc.Get(t.Context(), client.ObjectKeyFromObject(profile), profile); err != nil || !apimeta.IsStatusConditionTrue(profile.Status.Conditions, ProfileConditionReady) {
			t.Errorf("target %q: profile not ready: %+v %v", target, profile.Status.Conditions, err)
		}
	}
}

func TestSkippedTargetsAreAuditedOnce(t *testing.T) {
	counts := map[string]int{}
	log := funcr.New(func(_, args string) {
		for _, action := range []string{auditConsentDeny, auditConflict, auditForceDeny} {
			if strings.Contains(args, `="`+action+`"`) {
				counts[action]++
			}
		}
	}, funcr.Options{})
	expect := func(step string, consent, conflict, force int) {
		t.Helper()
		if counts[auditConsentDeny] != consent || counts[auditConflict] != conflict || counts[auditForceDeny] != force {
			t.Errorf("%s: unexpected audit counts %v", step, counts)
		}
	}
	closed := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "closed", Annotations: map[string]string{AnnotationAcceptFrom: ""}}}
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shared"}}
	src := ttlSecret()
	src.Annotations = map[string]string{AnnotationReplicateTo: "team,closed", AnnotationForceAdopt: "true"}
	c, _ := newSecretSmokeClient(t, src, closed, foreign.DeepCopy(), &corev1.Namespace{ObjectMeta: objectMeta("team")})
	r := &SecretReconciler{Client: c, Log: log, Recorder: events.NewFakeRecorder(50)}
	pass := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		pass()
	}
	expect("steady state", 1, 1, 1)

	// Consent granted, then withdrawn: the new denial is logged again.
	for _, accept := range []string{"*", ""} {
		closed.Annotations[AnnotationAcceptFrom] = accept
		if err := c.Update(t.Context(), closed); err != nil {
			t.Fatal(err)
		}
		pass()
	}
	expect("after change", 2, 1, 1)

	clear(counts)
	profile := testProfile("platform", "bundle", "Secret")
	profile.Spec.TargetNamespaces = []string{"team", "closed"}
	refusing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "closed", Annotations: map[string]string{AnnotationAcceptFrom: ""}}}
	pr := newProfileRec(t, newProfileClient(t, profile, refusing, foreign.DeepCopy(), &corev1.Namespace{ObjectMeta: objectMeta("team")},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared"}}))
	pr.Log = log
	for range 3 {
		if _, err := pr.Reconcile(t.Context(), profileReq("platform", "bundle")); err != nil {
			t.Fatal(err)
		}
	}
	expect("profile", 1, 1, 0)
}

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
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"

	spillwayv1 "spillway/api/v1"
)

// Marking an active source as managed must not strand its finalizer.
func TestSourceMarkedManagedIsReleased(t *testing.T) {
	src, replica := ttlSecret(), expiredSecret()
	src.Annotations[AnnotationManagedBy] = ManagedByValue
	src.Annotations[AnnotationReplicateToMatching] = "bad in ("
	p := sourceObjectPredicate()
	if !p.Create(event.CreateEvent{Object: src}) || !p.Update(event.UpdateEvent{ObjectOld: src, ObjectNew: src}) {
		t.Error("events of a source that still holds the finalizer are dropped")
	}
	if p.Create(event.CreateEvent{Object: replica}) || p.Update(event.UpdateEvent{ObjectOld: replica, ObjectNew: replica}) {
		t.Error("replica events reach the source reconciler")
	}
	c, _ := newSecretSmokeClient(t, src, replica, &corev1.Namespace{ObjectMeta: objectMeta("team")})
	r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
	if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(src), src); err != nil || controllerutil.ContainsFinalizer(src, FinalizerName) {
		t.Errorf("finalizer kept: %v %v", src.Finalizers, err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(replica), replica); !apierrors.IsNotFound(err) {
		t.Errorf("replica kept: %v", err)
	}
}

func TestDeniedPrefixesApplyToLabels(t *testing.T) {
	src := ttlSecret()
	src.Labels = map[string]string{
		"app": "shared", "argocd.argoproj.io/secret-type": "repository",
		"kustomize.toolkit.fluxcd.io/name": "apps", "spillway.kroy.io/other": "x",
	}
	c, _ := newSecretSmokeClient(t, src, &corev1.Namespace{ObjectMeta: objectMeta("team")})
	r := &SecretReconciler{Client: c, Recorder: events.NewFakeRecorder(10)}
	if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
		t.Fatal(err)
	}
	replica := &corev1.Secret{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: src.Name}, replica); err != nil {
		t.Fatal(err)
	}
	if len(replica.Labels) != 2 || replica.Labels["app"] != "shared" || replica.Labels[LabelManagedBy] != ManagedByValue {
		t.Errorf("unexpected labels: %v", replica.Labels)
	}
}

func TestAuditLogCoversAdoptionConsentAndProfileCleanup(t *testing.T) {
	var lines []string
	log := funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})
	expect := func(parts ...string) {
		t.Helper()
		for _, line := range lines {
			ok := strings.Contains(line, "replication audit")
			for _, part := range parts {
				ok = ok && strings.Contains(line, `="`+part+`"`)
			}
			if ok {
				return
			}
		}
		t.Errorf("no audit line with %v in %q", parts, lines)
	}

	src := ttlSecret()
	src.Annotations = map[string]string{AnnotationReplicateTo: "team,closed", AnnotationForceAdopt: "true"}
	existing := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: src.Name}}
	c, _ := newSecretSmokeClient(t, src, existing, &corev1.Namespace{ObjectMeta: objectMeta("team")},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "closed", Annotations: map[string]string{AnnotationAcceptFrom: ""}}})
	r := &SecretReconciler{Client: c, Log: log, Recorder: events.NewFakeRecorder(10), Opts: Options{AllowForceAdopt: true}}
	if _, err := r.Reconcile(t.Context(), profileReq(src.Namespace, src.Name)); err != nil {
		t.Fatal(err)
	}
	expect(auditAdopt, "team", modeAnnotation)
	expect(auditConsentDeny, "closed", modeAnnotation)

	stale := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "old", Name: "token", Annotations: map[string]string{
		AnnotationManagedBy: ManagedByValue, AnnotationProfileRef: "platform/bundle",
	}}}
	pr := newProfileRec(t, newProfileClient(t, testProfile("platform", "bundle", "Secret"), stale))
	pr.Log = log
	if _, err := pr.Reconcile(t.Context(), profileReq("platform", "bundle")); err != nil {
		t.Fatal(err)
	}
	expect(auditCleanup, "old", modeProfile, "platform")
}

func TestProfileReadyReportsSkippedWork(t *testing.T) {
	source := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "token"}}
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "token"}}
	held := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "team-b", Name: "token", Annotations: map[string]string{
		AnnotationManagedBy: ManagedByValue, AnnotationProfileRef: "platform/bundle",
	}}}
	closed := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-c", Annotations: map[string]string{AnnotationAcceptFrom: ""}}}
	badSelector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "env", Operator: metav1.LabelSelectorOpIn}}}
	for _, test := range []struct {
		name, reason, message string
		ready                 metav1.ConditionStatus
		to                    []string
		selector              *metav1.LabelSelector
		objs                  []client.Object
	}{
		{"conflict", "TargetConflict", "1 replica(s)", metav1.ConditionFalse, []string{"team-a"}, nil, []client.Object{source, foreign}},
		{"missing", "SourceMissing", "1 source(s)", metav1.ConditionFalse, []string{"team-a"}, nil, nil},
		{"invalid selector", "InvalidSelector", "paused", metav1.ConditionFalse, nil, badSelector, []client.Object{source, held}},
		{"consent denied", "SyncSucceeded", "1 replica(s) refused", metav1.ConditionTrue, []string{"team-b", "team-c"}, nil, []client.Object{source}},
	} {
		t.Run(test.name, func(t *testing.T) {
			profile := &spillwayv1.SpillwayProfile{
				ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "bundle"},
				Spec: spillwayv1.SpillwayProfileSpec{TargetNamespaces: test.to, TargetSelector: test.selector,
					Sources: []spillwayv1.ProfileSource{{Kind: "Secret", Name: "token"}}},
			}
			objs := []client.Object{profile, closed.DeepCopy(),
				&corev1.Namespace{ObjectMeta: objectMeta("team-a")}, &corev1.Namespace{ObjectMeta: objectMeta("team-b")}}
			for _, obj := range test.objs {
				objs = append(objs, obj.DeepCopyObject().(client.Object))
			}
			c := newProfileClient(t, objs...)
			if _, err := newProfileRec(t, c).Reconcile(t.Context(), profileReq("platform", "bundle")); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(profile), profile); err != nil {
				t.Fatal(err)
			}
			cond := apimeta.FindStatusCondition(profile.Status.Conditions, ProfileConditionReady)
			if cond == nil || cond.Status != test.ready || cond.Reason != test.reason || !strings.Contains(cond.Message, test.message) {
				t.Errorf("unexpected Ready condition: %+v", cond)
			}
			if test.selector != nil {
				if err := c.Get(t.Context(), client.ObjectKeyFromObject(held), &corev1.Secret{}); err != nil {
					t.Errorf("held replica removed while paused: %v", err)
				}
			}
		})
	}
}

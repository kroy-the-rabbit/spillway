package controller

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestImmutableReplicaReplacement(t *testing.T) {
	for _, test := range []struct {
		name      string
		managed   bool
		immutable bool
		project   bool
		want      controllerutil.OperationResult
	}{
		{"binary data changed", true, true, true, controllerutil.OperationResultCreated},
		{"only metadata changed", true, true, false, controllerutil.OperationResultUpdated},
		{"mutable replica", true, false, true, controllerutil.OperationResultUpdated},
		{"adoption never deletes", false, true, true, controllerutil.OperationResultUpdated},
	} {
		t.Run(test.name, func(t *testing.T) {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "settings", Namespace: "target", UID: "original"},
				Immutable:  &test.immutable,
				BinaryData: map[string][]byte{"public": {1}, "private": {2}},
			}
			if test.managed {
				cm.Annotations = map[string]string{AnnotationManagedBy: ManagedByValue, AnnotationProfileRef: "platform/profile"}
			}
			c := fake.NewClientBuilder().WithObjects(cm).Build()
			target := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cm.Name, Namespace: cm.Namespace}}
			op, err := writeReplica(t.Context(), c, target, func() error {
				target.Labels = map[string]string{"updated": "yes"}
				if test.project {
					delete(target.BinaryData, "private")
				}
				return nil
			}, nil)
			if err != nil || op != test.want {
				t.Fatalf("write returned %s, %v", op, err)
			}
			var current corev1.ConfigMap
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(cm), &current); err != nil {
				t.Fatal(err)
			}
			if _, exists := current.BinaryData["private"]; exists == test.project || current.Labels["updated"] != "yes" ||
				current.Annotations[AnnotationProfileRef] != cm.Annotations[AnnotationProfileRef] {
				t.Fatal("unexpected projected data or ownership")
			}
			if (current.UID != cm.UID) != (test.want == controllerutil.OperationResultCreated) {
				t.Fatalf("unexpected UID %s", current.UID)
			}
		})
	}
}

func TestReplicaReplacementStopsOnDeleteConflict(t *testing.T) {
	original := expiredSecret()
	original.Type = corev1.SecretTypeBasicAuth
	original.Data = map[string][]byte{"username": []byte("fixture")}
	injected := errors.New("delete conflict")
	c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(original).Build(), interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return injected },
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Fatal("attempted to recreate after failed delete")
			return nil
		},
	})
	target := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: original.Namespace, Name: original.Name}}
	_, err := writeReplica(t.Context(), c, target, func() error {
		target.Type = corev1.SecretTypeOpaque
		target.Data = nil
		return nil
	}, nil)
	if !errors.Is(err, injected) {
		t.Fatalf("expected delete conflict, got %v", err)
	}
}

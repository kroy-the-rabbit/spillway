package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// writeReplica checks ownership and applies the projection to the same version
// we read. Only a known immutable-field transition can trigger replacement.
// Ordinary update failures must leave the existing replica intact.
// beforeReplace, if set, runs before a replica is deleted for replacement.
// An error from it leaves the replica in place.
func writeReplica(ctx context.Context, c client.Client, target client.Object, mutate controllerutil.MutateFn, beforeReplace func() error) (controllerutil.OperationResult, error) {
	var original client.Object
	err := c.Get(ctx, client.ObjectKeyFromObject(target), target)
	switch {
	case err == nil:
		original = target.DeepCopyObject().(client.Object)
	case !apierrors.IsNotFound(err):
		return controllerutil.OperationResultNone, err
	}
	if err := mutate(); err != nil {
		return controllerutil.OperationResultNone, err
	}
	if original != nil {
		if equality.Semantic.DeepEqual(original, target) {
			return controllerutil.OperationResultNone, nil
		}
		// A force-adopt request permits an update, never deletion of an
		// unmanaged object. The caller has already checked the exact owner.
		if !isManagedReplica(original) || !requiresReplacement(original, target) {
			if err := c.Update(ctx, target); err != nil {
				return controllerutil.OperationResultNone, err
			}
			return controllerutil.OperationResultUpdated, nil
		}
		if beforeReplace != nil {
			if err := beforeReplace(); err != nil {
				return controllerutil.OperationResultNone, err
			}
		}
		if err := safeDelete(ctx, c, original); err != nil {
			return controllerutil.OperationResultNone, err
		}
		// Carry only desired metadata, including the original expiry. A
		// concurrent claimant will cause Create to fail and ownership to be
		// rechecked on retry.
		meta := metav1.ObjectMeta{
			Name: target.GetName(), Namespace: target.GetNamespace(),
			Labels: target.GetLabels(), Annotations: target.GetAnnotations(),
		}
		switch obj := target.(type) {
		case *corev1.Secret:
			obj.ObjectMeta = meta
		case *corev1.ConfigMap:
			obj.ObjectMeta = meta
		}
	}
	if err := c.Create(ctx, target); err != nil {
		return controllerutil.OperationResultNone, err
	}
	return controllerutil.OperationResultCreated, nil
}

func requiresReplacement(original, target client.Object) bool {
	switch old := original.(type) {
	case *corev1.Secret:
		next := target.(*corev1.Secret)
		// Secret type is immutable even for mutable Secret data.
		if old.Type != next.Type {
			return true
		}
		return old.Immutable != nil && *old.Immutable &&
			(next.Immutable == nil || !*next.Immutable || !equality.Semantic.DeepEqual(old.Data, next.Data))
	case *corev1.ConfigMap:
		next := target.(*corev1.ConfigMap)
		return old.Immutable != nil && *old.Immutable &&
			(next.Immutable == nil || !*next.Immutable || !equality.Semantic.DeepEqual(old.Data, next.Data) ||
				!equality.Semantic.DeepEqual(old.BinaryData, next.BinaryData))
	}
	return false
}

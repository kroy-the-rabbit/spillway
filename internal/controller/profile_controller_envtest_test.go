package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	spillwayv1 "spillway/api/v1"
)

func TestProfileEnvtest_SourceWatchesWithoutSelfHeal(t *testing.T) {
	cfg := startCRDEnvtest(t)
	scheme := newProfileScheme(t)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &ProfileReconciler{
		Client: mgr.GetClient(), Scheme: scheme, Log: ctrl.Log.WithName("profile"),
		Recorder: mgr.GetEventRecorder("spillway-profile"), SelfHealInterval: 0,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("manager exited: %v", err)
		}
	}()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache failed to sync")
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	mustCreateNamespace(t, ctx, c, "platform")
	mustCreateNamespace(t, ctx, c, "team")
	profile := &spillwayv1.SpillwayProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "bundle", Namespace: "platform"},
		Spec: spillwayv1.SpillwayProfileSpec{
			TargetNamespaces: []string{"team"},
			Sources:          []spillwayv1.ProfileSource{{Kind: "Secret", Name: "shared"}, {Kind: "ConfigMap", Name: "shared"}},
		},
	}
	if err := c.Create(ctx, profile); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, 100*time.Millisecond, func() (bool, error) {
		var p spillwayv1.SpillwayProfile
		err := c.Get(ctx, client.ObjectKeyFromObject(profile), &p)
		return len(p.Status.Conditions) > 0, err
	}, "initial reconcile without sources")

	key := client.ObjectKey{Namespace: "team", Name: "shared"}
	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared"},
		Type:       corev1.SecretTypeBasicAuth,
		Data:       map[string][]byte{"username": []byte("fixture"), "key": []byte("first")},
	}
	waitSecret := func(want string) {
		t.Helper()
		waitFor(t, 10*time.Second, 100*time.Millisecond, func() (bool, error) {
			var replica corev1.Secret
			err := c.Get(ctx, key, &replica)
			return string(replica.Data["key"]) == want, client.IgnoreNotFound(err)
		}, "Secret value "+want)
	}
	if err := c.Create(ctx, src); err != nil {
		t.Fatal(err)
	}
	waitSecret("first")
	src.Data["key"] = []byte("second")
	if err := c.Update(ctx, src); err != nil {
		t.Fatal(err)
	}
	waitSecret("second")

	// Removing the required basic-auth key changes the Secret type, which
	// Kubernetes rejects on an in-place update. Confirm old keys disappear.
	for _, project := range []bool{true, false} {
		patch := `{"spec":{"sources":[{"kind":"Secret","name":"shared","includeKeys":["key"]},{"kind":"ConfigMap","name":"shared"}]}}`
		wantType := corev1.SecretTypeOpaque
		if !project {
			patch = `{"spec":{"sources":[{"kind":"Secret","name":"shared"},{"kind":"ConfigMap","name":"shared"}]}}`
			wantType = corev1.SecretTypeBasicAuth
		}
		if err := c.Patch(ctx, profile, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
			t.Fatal(err)
		}
		waitFor(t, 10*time.Second, 100*time.Millisecond, func() (bool, error) {
			var replica corev1.Secret
			err := c.Get(ctx, key, &replica)
			_, hasUsername := replica.Data["username"]
			return replica.Type == wantType && hasUsername != project && string(replica.Data["key"]) == "second" &&
				replica.Annotations[AnnotationProfileRef] == "platform/bundle", client.IgnoreNotFound(err)
		}, "profile projection to "+string(wantType))
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "shared"},
		Data:       map[string]string{"key": "config"},
	}
	if err := c.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, 100*time.Millisecond, func() (bool, error) {
		var replica corev1.ConfigMap
		err := c.Get(ctx, key, &replica)
		return replica.Data["key"] == "config", client.IgnoreNotFound(err)
	}, "ConfigMap creation")
	if err := c.Delete(ctx, cm); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, 100*time.Millisecond, func() (bool, error) {
		err := c.Get(ctx, key, &corev1.ConfigMap{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}, "ConfigMap cleanup after source deletion")
	waitSecret("second")
}

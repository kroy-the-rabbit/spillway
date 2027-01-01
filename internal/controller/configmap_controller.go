package controller

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type ConfigMapReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Log      logr.Logger
	Recorder events.EventRecorder
	// SelfHealInterval requeues active source objects to recover from missed watch events.
	SelfHealInterval time.Duration
	// OrphanAuditInterval sets how often to scan for and delete orphaned replicas
	// whose source no longer exists. Zero (default) disables the audit.
	OrphanAuditInterval time.Duration
	// Opts holds cluster-level security policy settings.
	Opts Options

	skips     skipTracker
	auditMu   sync.Mutex
	lastAudit time.Time
}

// configMapReconcileConfig returns the type-specific reconcile configuration for
// the ConfigMapReconciler, used by the shared reconcileObject function.
func configMapReconcileConfig() reconcileConfig[*corev1.ConfigMap] {
	return reconcileConfig[*corev1.ConfigMap]{
		kind:                  "ConfigMap",
		replicaSourceFieldIdx: configMapReplicaSourceFieldIdx,
		applyData: func(src, target *corev1.ConfigMap, kf keyFilter) {
			target.Immutable = ptrBool(src.Immutable)
			target.Data = kf.applyString(src.Data)
			target.BinaryData = kf.applyBytes(src.BinaryData)
		},
		newObject: func() *corev1.ConfigMap { return &corev1.ConfigMap{} },
		listReplicas: func(ctx context.Context, c client.Client, fieldIdx, sourceFrom string) ([]*corev1.ConfigMap, error) {
			var all corev1.ConfigMapList
			if err := c.List(ctx, &all, client.MatchingFields{fieldIdx: sourceFrom}); err != nil {
				return nil, err
			}
			out := make([]*corev1.ConfigMap, len(all.Items))
			for i := range all.Items {
				out[i] = &all.Items[i]
			}
			return out, nil
		},
	}
}

func (r *ConfigMapReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("configmap", req.String())

	var src corev1.ConfigMap
	if err := r.Get(ctx, req.NamespacedName, &src); err != nil {
		if apierrors.IsNotFound(err) {
			r.skips.report(log, modeAnnotation, sourceFromValue("ConfigMap", req.Namespace, req.Name), nil)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if isReplicaOnly(&src) {
		return ctrl.Result{}, nil
	}

	cfg := configMapReconcileConfig()
	cfg.Opts = r.Opts
	cfg.skips = &r.skips
	result, err := reconcileObject(ctx, r.Client, log, r.Recorder, r.SelfHealInterval, cfg, &src)
	if err != nil {
		return result, err
	}

	// Run orphan audit if interval has elapsed.
	if r.OrphanAuditInterval > 0 {
		r.auditMu.Lock()
		due := time.Since(r.lastAudit) >= r.OrphanAuditInterval
		if due {
			r.lastAudit = time.Now()
		}
		r.auditMu.Unlock()
		if due {
			if auditErr := r.auditOrphanedConfigMapReplicas(ctx); auditErr != nil {
				r.Log.Error(auditErr, "orphan audit failed")
			}
		}
	}

	return result, nil
}

// auditOrphanedConfigMapReplicas scans all managed ConfigMap replicas and deletes
// any whose source ConfigMap no longer exists. Profile replicas are skipped.
func (r *ConfigMapReconciler) auditOrphanedConfigMapReplicas(ctx context.Context) error {
	var all corev1.ConfigMapList
	if err := r.List(ctx, &all, client.MatchingLabels{LabelManagedBy: ManagedByValue}); err != nil {
		return err
	}
	for i := range all.Items {
		replica := &all.Items[i]
		// A label alone is insufficient evidence of ownership.
		if !isManagedReplica(replica) || isProfileReplica(replica) {
			continue
		}
		sourceFrom := replica.Annotations[AnnotationSourceFrom]
		ns, name, ok := parseSourceFrom("ConfigMap", sourceFrom)
		if !ok {
			continue
		}
		var src corev1.ConfigMap
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &src); err != nil {
			if apierrors.IsNotFound(err) {
				auditLog(r.Log, auditCleanup, modeAnnotation, "ConfigMap", ns, name, replica.Namespace,
					"source no longer exists; deleting orphaned replica")
				if delErr := safeDelete(ctx, r.Client, replica); delErr != nil {
					r.Log.Error(delErr, "failed to delete orphaned ConfigMap replica")
				}
			}
		}
	}
	return nil
}

func (r *ConfigMapReconciler) sourceRequestsForNamespace(ctx context.Context, obj client.Object) []ctrl.Request {
	ns, ok := obj.(*corev1.Namespace)
	if !ok || ns == nil {
		return nil
	}

	var all corev1.ConfigMapList
	if err := r.List(ctx, &all, client.MatchingFields{cmSourceTargetingFieldIdx: "true"}); err != nil {
		r.Log.Error(err, "failed to list configmaps for namespace event fan-out", "namespace", ns.Name)
		return nil
	}

	reqs := make([]ctrl.Request, 0)
	for i := range all.Items {
		src := &all.Items[i]
		if isManagedReplica(src) {
			continue
		}
		match, err := namespaceChangeAffectsSource(src, ns, r.Opts.ProtectedNamespaces)
		if err != nil {
			r.Log.V(1).Info("skipping namespace fan-out for configmap due to invalid selector", "configmap", client.ObjectKeyFromObject(src).String(), "error", err.Error())
			continue
		}
		if !match {
			continue
		}
		reqs = append(reqs, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(src)})
	}
	return reqs
}

func (r *ConfigMapReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := registerConfigMapReplicaIndex(context.Background(), mgr); err != nil {
		return err
	}
	if err := registerConfigMapSourceTargetingIndex(context.Background(), mgr); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.ConfigMap{}, builder.WithPredicates(sourceObjectPredicate())).
		Watches(
			&corev1.ConfigMap{},
			handler.Funcs{
				DeleteFunc: func(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					enqueueReplicaDeleteSourceRemap(ctx, r.Log, q, "ConfigMap", evt)
				},
			},
			builder.WithPredicates(managedReplicaDeleteOnlyPredicate()),
		).
		Watches(
			&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(r.sourceRequestsForNamespace),
			builder.WithPredicates(namespaceEventPredicate()),
		).
		Complete(r)
}

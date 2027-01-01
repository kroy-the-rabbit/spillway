package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spillwayv1 "spillway/api/v1"
)

const profileSourceFieldIdx = "spillway.kroy.io/index.profile-source"

// Condition type constants for SpillwayProfile status.
const (
	// ProfileConditionReady is True when all sources synced successfully,
	// False on any error, Unknown while reconciling.
	ProfileConditionReady = "Ready"

	// ProfileConditionSourcesAvailable is True when all sources in spec exist,
	// False if any source is missing.
	ProfileConditionSourcesAvailable = "SourcesAvailable"
)

// ProfileReconciler reconciles SpillwayProfile objects.
type ProfileReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	Log              logr.Logger
	Recorder         events.EventRecorder
	SelfHealInterval time.Duration
	// Opts holds cluster-level security policy settings.
	Opts Options

	skips skipTracker
}

func (r *ProfileReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("profile", req.String())

	var profile spillwayv1.SpillwayProfile
	if err := r.Get(ctx, req.NamespacedName, &profile); err != nil {
		if apierrors.IsNotFound(err) {
			r.skips.report(log, modeProfile, req.String(), nil)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	profileRef := fmt.Sprintf("%s/%s", profile.Namespace, profile.Name)

	// Handle deletion.
	if !profile.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&profile, FinalizerName) {
			if err := r.cleanupStaleProfileReplicas(ctx, profileRef, nil); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(&profile, FinalizerName)
			return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, &profile))
		}
		return ctrl.Result{}, nil
	}

	// Ensure finalizer.
	if ensureFinalizer(&profile) {
		if err := r.Update(ctx, &profile); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Build target selector from profile spec.
	include := buildTargetSelector(profile.Spec.TargetNamespaces)
	exclude := buildTargetSelector(profile.Spec.ExcludeNamespaces)

	// An invalid exclusion pauses writes. Cleanup still runs, so consent and
	// target changes keep revoking access.
	var pauseReason string
	var pauseErr error
	if excludeErr := validateExcludeTokens(profile.Spec.ExcludeNamespaces); excludeErr != nil {
		pauseReason, pauseErr = "InvalidExclude", fmt.Errorf("invalid excludeNamespaces: %w", excludeErr)
		recordReplicationOutcome("Profile", modeProfile, "invalid_exclude", 1)
		log.Info("invalid excludeNamespaces; replication paused until it is fixed", "error", excludeErr.Error())
		r.Recorder.Eventf(&profile, nil, corev1.EventTypeWarning, "InvalidExclude", "Reconcile",
			"Invalid excludeNamespaces, replication paused: %v", excludeErr)
	}

	var matchingSel labels.Selector
	if profile.Spec.TargetSelector != nil {
		sel, err := metav1.LabelSelectorAsSelector(profile.Spec.TargetSelector)
		if err != nil {
			recordReplicationOutcome("Profile", modeProfile, "invalid_selector", 1)
			log.Info("invalid targetSelector; replication paused until it is fixed", "error", err.Error())
			r.Recorder.Eventf(&profile, nil, corev1.EventTypeWarning, "InvalidSelector", "Reconcile",
				"Invalid targetSelector, replication paused: %v", err)
			pauseReason, pauseErr = "InvalidSelector", fmt.Errorf("invalid targetSelector: %w", err)
			// The targets are unknown, so check only the namespaces already served.
			if err := r.includeServedNamespaces(ctx, profileRef, include); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			matchingSel = sel
		}
	}

	// Resolve candidate target namespaces first, then enforce accept-from per source.
	targets, err := resolveNamespaceCandidates(ctx, r.Client, include, exclude, matchingSel, profile.Namespace, r.Opts)
	if err != nil {
		return ctrl.Result{}, err
	}
	sync := profileSync{
		profileRef: profileRef,
		paused:     pauseErr != nil,
		targets:    targets,
		desired:    make(map[string]struct{}),
		replicated: make(map[string]struct{}),
		skips:      make(map[skipKey]string),
	}
	for _, spec := range profile.Spec.Sources {
		switch spec.Kind {
		case "Secret":
			syncProfileSource(ctx, r, log, &sync, profile.Namespace, spec, secretReconcileConfig())
		case "ConfigMap":
			syncProfileSource(ctx, r, log, &sync, profile.Namespace, spec, configMapReconcileConfig())
		default:
			recordReplicationOutcome("Profile", modeProfile, "unknown_kind", 1)
			log.Info("unknown source kind in profile, skipping", "kind", spec.Kind, "name", spec.Name)
		}
	}

	r.skips.report(log, modeProfile, profileRef, sync.skips)
	errs := sync.errs
	if cleanErr := r.cleanupStaleProfileReplicas(ctx, profileRef, sync.desired); cleanErr != nil {
		errs = append(errs, cleanErr)
	}

	// Build status conditions.
	now := metav1.Now()
	sourcesAvailableCond := metav1.Condition{
		Type:               ProfileConditionSourcesAvailable,
		ObservedGeneration: profile.Generation,
		LastTransitionTime: now,
	}
	switch {
	case sync.sourceReadFailed:
		sourcesAvailableCond.Status = metav1.ConditionUnknown
		sourcesAvailableCond.Reason = "SourceReadFailed"
		sourcesAvailableCond.Message = "Could not verify every source."
	case sync.missingSources == 0:
		sourcesAvailableCond.Status = metav1.ConditionTrue
		sourcesAvailableCond.Reason = "AllSourcesFound"
		sourcesAvailableCond.Message = "All sources listed in spec were found."
	default:
		sourcesAvailableCond.Status = metav1.ConditionFalse
		sourcesAvailableCond.Reason = "SourceMissing"
		sourcesAvailableCond.Message = fmt.Sprintf("%d source(s) missing or already managed by Spillway.", sync.missingSources)
	}

	readyCond := metav1.Condition{
		Type:               ProfileConditionReady,
		ObservedGeneration: profile.Generation,
		LastTransitionTime: now,
	}
	switch {
	case pauseErr != nil:
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = pauseReason
		readyCond.Message = fmt.Sprintf("Replication paused: %v.", pauseErr)
	case len(errs) == 0 && sync.missingSources > 0:
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = "SourceMissing"
		readyCond.Message = sourcesAvailableCond.Message
	case len(errs) == 0 && sync.conflicts > 0:
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = "TargetConflict"
		readyCond.Message = fmt.Sprintf("Skipped %d replica(s): an object not owned by this profile already exists.", sync.conflicts)
	case len(errs) == 0:
		readyCond.Status = metav1.ConditionTrue
		readyCond.Reason = "SyncSucceeded"
		readyCond.Message = "All sources synced successfully."
		if sync.denied > 0 {
			readyCond.Message = fmt.Sprintf("All sources synced. %d replica(s) refused by namespace consent.", sync.denied)
		}
	default:
		readyCond.Status = metav1.ConditionFalse
		readyCond.Reason = "SyncFailed"
		readyCond.Message = fmt.Sprintf("Encountered %d error(s) during replication.", len(errs))
	}

	previous := profile.Status.DeepCopy()
	if !sync.paused {
		profile.Status.ReplicatedNamespaces = slices.Sorted(maps.Keys(sync.replicated))
	}
	apimeta.SetStatusCondition(&profile.Status.Conditions, sourcesAvailableCond)
	apimeta.SetStatusCondition(&profile.Status.Conditions, readyCond)
	if !equality.Semantic.DeepEqual(*previous, profile.Status) {
		if err := r.Status().Update(ctx, &profile); err != nil && !apierrors.IsNotFound(err) {
			if apierrors.IsConflict(err) && len(errs) == 0 {
				// Recompute against the latest spec once the cache catches up.
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			errs = append(errs, fmt.Errorf("update profile status: %w", err))
		}
	}

	if len(errs) == 0 && sync.changed > 0 {
		r.Recorder.Eventf(&profile, nil, corev1.EventTypeNormal, "ReplicationSucceeded", "Reconcile",
			"Applied %d change(s) across %d target namespace(s)", sync.changed, len(targets))
	} else if len(errs) > 0 {
		r.Recorder.Eventf(&profile, nil, corev1.EventTypeWarning, "ReplicationFailed", "Reconcile",
			"Encountered %d error(s) during replication", len(errs))
	}

	result := ctrl.Result{}
	if len(errs) == 0 && !sync.paused && r.SelfHealInterval > 0 {
		result.RequeueAfter = r.SelfHealInterval
	}
	return result, errors.Join(errs...)
}

// Keep cleanup intent separate from successful writes. A transient failure
// must not turn an in-scope replica into a deletion candidate.
type profileSync struct {
	profileRef       string
	paused           bool
	targets          []*corev1.Namespace
	desired          map[string]struct{}
	replicated       map[string]struct{}
	changed          int
	missingSources   int
	conflicts        int
	denied           int
	skips            map[skipKey]string
	sourceReadFailed bool
	errs             []error
}

func syncProfileSource[T client.Object](
	ctx context.Context, r *ProfileReconciler, log logr.Logger, sync *profileSync,
	namespace string, spec spillwayv1.ProfileSource, cfg reconcileConfig[T],
) {
	src := cfg.newObject()
	readErr := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: spec.Name}, src)
	if apierrors.IsNotFound(readErr) || (readErr == nil && isManagedReplica(src)) {
		recordReplicationOutcome(spec.Kind, modeProfile, "source_missing", 1)
		log.Info("source missing or already managed", "kind", spec.Kind, "name", spec.Name)
		sync.missingSources++
		return
	}
	if readErr != nil {
		recordReplicationOutcome(spec.Kind, modeProfile, "error", 1)
		sync.sourceReadFailed = true
		sync.errs = append(sync.errs, readErr)
	}

	kf := keyFilterFromLists(spec.IncludeKeys, spec.ExcludeKeys)
	for _, ns := range sync.targets {
		if !checkNamespaceConsentWithKind(ns, spec.Kind, namespace, spec.Name, r.Opts.requiresConsent(ns.Name)) {
			recordReplicationOutcome(spec.Kind, modeProfile, "consent_denied", 1)
			sync.skips[skipKey{auditConsentDeny, spec.Kind, namespace, spec.Name, ns.Name}] = "namespace consent denies source"
			sync.denied++
			continue
		}
		sync.desired[sourceFromValue(spec.Kind, ns.Name, spec.Name)] = struct{}{}
		if readErr != nil || sync.paused {
			continue
		}

		target := cfg.newObject()
		target.SetName(spec.Name)
		target.SetNamespace(ns.Name)
		op, err := writeReplica(ctx, r.Client, target, func() error {
			if err := ensureProfileOwnership(target, spec.Kind, sync.profileRef); err != nil {
				return err
			}
			labels := target.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels[LabelManagedBy] = ManagedByValue
			target.SetLabels(labels)
			target.SetAnnotations(map[string]string{
				AnnotationManagedBy:  ManagedByValue,
				AnnotationProfileRef: sync.profileRef,
			})
			cfg.applyData(src, target, kf)
			return nil
		}, nil)
		if isOwnershipConflict(err) {
			recordReplicationOutcome(spec.Kind, modeProfile, "conflict", 1)
			sync.skips[skipKey{auditConflict, spec.Kind, namespace, spec.Name, ns.Name}] = err.Error()
			sync.conflicts++
			continue
		}
		if err != nil {
			recordReplicationOutcome(spec.Kind, modeProfile, "error", 1)
			log.Error(err, "failed to sync profile replica", "kind", spec.Kind, "namespace", ns.Name, "name", spec.Name)
			sync.errs = append(sync.errs, err)
			continue
		}
		sync.replicated[ns.Name] = struct{}{}
		if action := reconcileActionFromOperationResult(op); action != "" {
			sync.changed++
			recordReplicationOutcome(spec.Kind, modeProfile, "success", 1)
			ReconcileChangesTotal.WithLabelValues(spec.Kind, action).Inc()
			auditLog(log, action, modeProfile, spec.Kind, namespace, spec.Name, ns.Name, "")
		}
	}
}

// includeServedNamespaces adds the namespaces that hold replicas of the profile.
func (r *ProfileReconciler) includeServedNamespaces(ctx context.Context, profileRef string, include targetSelector) error {
	secrets, err := secretReconcileConfig().listReplicas(ctx, r.Client, secretProfileRefFieldIdx, profileRef)
	if err != nil {
		return err
	}
	configMaps, err := configMapReconcileConfig().listReplicas(ctx, r.Client, configMapProfileRefFieldIdx, profileRef)
	if err != nil {
		return err
	}
	for _, obj := range secrets {
		include.exact[obj.Namespace] = struct{}{}
	}
	for _, obj := range configMaps {
		include.exact[obj.Namespace] = struct{}{}
	}
	return nil
}

// cleanupStaleProfileReplicas deletes profile-owned replicas not present in desired.
// Pass nil desired to delete all replicas (used during profile deletion).
func (r *ProfileReconciler) cleanupStaleProfileReplicas(ctx context.Context, profileRef string, desired map[string]struct{}) error {
	return errors.Join(
		cleanupProfileKind(ctx, r, profileRef, desired, secretReconcileConfig(), secretProfileRefFieldIdx),
		cleanupProfileKind(ctx, r, profileRef, desired, configMapReconcileConfig(), configMapProfileRefFieldIdx),
	)
}

func cleanupProfileKind[T client.Object](ctx context.Context, r *ProfileReconciler, profileRef string, desired map[string]struct{}, cfg reconcileConfig[T], index string) error {
	items, err := cfg.listReplicas(ctx, r.Client, index, profileRef)
	if err != nil {
		return err
	}
	var errs []error
	for _, obj := range items {
		if !matchesProfile(obj, profileRef) {
			continue
		}
		if _, keep := desired[sourceFromValue(cfg.kind, obj.GetNamespace(), obj.GetName())]; keep {
			continue
		}
		if err := safeDelete(ctx, r.Client, obj); err != nil {
			errs = append(errs, err)
			continue
		}
		profileNamespace, _, _ := strings.Cut(profileRef, "/")
		auditLog(r.Log.WithValues("profile", profileRef), auditCleanup, modeProfile, cfg.kind, profileNamespace, obj.GetName(), obj.GetNamespace(),
			"replica no longer in desired set; deleting")
		CleanupDeletesTotal.WithLabelValues(cfg.kind).Inc()
		ReconcileChangesTotal.WithLabelValues(cfg.kind, "delete").Inc()
	}
	return errors.Join(errs...)
}

func profileSourceIndexValues(obj client.Object) []string {
	profile := obj.(*spillwayv1.SpillwayProfile)
	keys := make([]string, 0, len(profile.Spec.Sources))
	for _, spec := range profile.Spec.Sources {
		keys = append(keys, spec.Kind+"/"+spec.Name)
	}
	return keys
}

// Only enqueue profiles that reference this kind and name in their own namespace.
func (r *ProfileReconciler) profilesForSource(kind string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []ctrl.Request {
		var profiles spillwayv1.SpillwayProfileList
		if err := r.List(ctx, &profiles, client.InNamespace(obj.GetNamespace()),
			client.MatchingFields{profileSourceFieldIdx: kind + "/" + obj.GetName()}); err != nil {
			r.Log.Error(err, "failed to list profiles for source", "kind", kind, "source", client.ObjectKeyFromObject(obj))
			return nil
		}
		return profileRequests(profiles.Items)
	}
}

// sourceRequestsForNamespace fans out namespace create/update events to all profiles.
func (r *ProfileReconciler) sourceRequestsForNamespace(ctx context.Context, obj client.Object) []ctrl.Request {
	if _, ok := obj.(*corev1.Namespace); !ok {
		return nil
	}
	var profiles spillwayv1.SpillwayProfileList
	if err := r.List(ctx, &profiles); err != nil {
		r.Log.Error(err, "failed to list profiles for namespace event")
		return nil
	}
	return profileRequests(profiles.Items)
}

func profileRequests(profiles []spillwayv1.SpillwayProfile) []ctrl.Request {
	reqs := make([]ctrl.Request, 0, len(profiles))
	for i := range profiles {
		reqs = append(reqs, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&profiles[i])})
	}
	return reqs
}

// A status write or adding our own finalizer does not change replication
// intent. Keep informer resyncs, spec changes, deletion and finalizer removal.
func profilePredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			old, current := e.ObjectOld, e.ObjectNew
			return old.GetResourceVersion() == current.GetResourceVersion() ||
				old.GetGeneration() != current.GetGeneration() ||
				!current.GetDeletionTimestamp().IsZero() ||
				!controllerutil.ContainsFinalizer(current, FinalizerName)
		},
	}
}

func (r *ProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &spillwayv1.SpillwayProfile{}, profileSourceFieldIdx, profileSourceIndexValues); err != nil {
		return err
	}
	if err := registerSecretProfileRefIndex(context.Background(), mgr); err != nil {
		return err
	}
	if err := registerConfigMapProfileRefIndex(context.Background(), mgr); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&spillwayv1.SpillwayProfile{}, builder.WithPredicates(profilePredicate())).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.profilesForSource("Secret")), builder.WithPredicates(sourceObjectPredicate())).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.profilesForSource("ConfigMap")), builder.WithPredicates(sourceObjectPredicate())).
		Watches(
			&corev1.Secret{},
			handler.Funcs{
				DeleteFunc: func(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					enqueueProfileFromReplicaDelete(ctx, r.Log, q, evt)
				},
			},
			builder.WithPredicates(profileReplicaDeleteOnlyPredicate()),
		).
		Watches(
			&corev1.ConfigMap{},
			handler.Funcs{
				DeleteFunc: func(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					enqueueProfileFromReplicaDelete(ctx, r.Log, q, evt)
				},
			},
			builder.WithPredicates(profileReplicaDeleteOnlyPredicate()),
		).
		Watches(
			&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(r.sourceRequestsForNamespace),
			builder.WithPredicates(namespaceEventPredicate()),
		).
		Complete(r)
}

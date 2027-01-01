package controller

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// reconcileConfig holds the type-specific callbacks and metadata needed to
// run the shared replication reconcile loop for either Secrets or ConfigMaps.
//
// Both SecretReconciler and ConfigMapReconciler embed this config and delegate
// their Reconcile method to reconcileObject.
type reconcileConfig[T client.Object] struct {
	// kind is "Secret" or "ConfigMap" — used for logging and metrics.
	kind string

	// replicaSourceFieldIdx is the field index name used to list replicas by source.
	replicaSourceFieldIdx string

	// applyData copies type-specific data fields from src into target.
	// It is called inside the writeReplica mutate function.
	applyData func(src, target T, kf keyFilter)

	// newObject returns a new empty object of type T.
	newObject func() T

	// listReplicas lists all replicas for a given source descriptor.
	listReplicas func(ctx context.Context, c client.Client, fieldIdx, sourceFrom string) ([]T, error)

	// skips deduplicates audit entries for targets that stay skipped.
	skips *skipTracker

	// Opts contains cluster-level security policy settings for this reconcile run.
	Opts Options
}

// reconcileObject contains the shared reconcile logic used by both
// SecretReconciler and ConfigMapReconciler. It is parameterised on the object
// type T (corev1.Secret or corev1.ConfigMap).
func reconcileObject[T client.Object](
	ctx context.Context,
	c client.Client,
	log logr.Logger,
	recorder events.EventRecorder,
	selfHealInterval time.Duration,
	cfg reconcileConfig[T],
	src T,
) (ctrl.Result, error) {
	desc := sourceDescriptor{
		kind:      cfg.kind,
		namespace: src.GetNamespace(),
		name:      src.GetName(),
	}

	// A broken selector must never strand a terminating source on our finalizer.
	// Neither may a source that someone marked as managed.
	deleting := !src.GetDeletionTimestamp().IsZero() || isManagedReplica(src)
	selector := listTargetSelector(src)
	excludeSelector := listExcludeSelector(src)
	matchingSel, err := listMatchingSelector(src)
	if err != nil && !deleting {
		reportInvalidAnnotation(log, recorder, src, cfg.kind, "invalid_selector", "InvalidSelector", AnnotationReplicateToMatching, err)
		// The targets are unknown, so check only the namespaces already served.
		items, err := cfg.listReplicas(ctx, c, cfg.replicaSourceFieldIdx, desc.sourceFrom())
		if err != nil {
			return ctrl.Result{}, err
		}
		for _, obj := range items {
			selector.exact[obj.GetNamespace()] = struct{}{}
		}
		targets, err := resolveTargetNamespaces(ctx, c, selector, excludeSelector, nil, cfg.kind, desc.namespace, desc.name, cfg.Opts)
		if err != nil {
			return ctrl.Result{}, err
		}
		return pauseReplication(ctx, c, log, cfg, desc, src, targets)
	}
	if deleting || (selector.empty() && matchingSel == nil) {
		if controllerutil.ContainsFinalizer(src, FinalizerName) {
			if _, err := cleanupReplicas(ctx, c, log, cfg, desc, nil); err != nil {
				return ctrl.Result{}, err
			}
			removeFinalizer(src)
			return ctrl.Result{}, client.IgnoreNotFound(c.Update(ctx, src))
		}
		return ctrl.Result{}, nil
	}

	if ensureFinalizer(src) {
		if err := c.Update(ctx, src); err != nil {
			return ctrl.Result{}, err
		}
	}

	targets, denied, err := resolveConsentingNamespaces(ctx, c, selector, excludeSelector, matchingSel, cfg.kind, src.GetNamespace(), src.GetName(), cfg.Opts)
	if err != nil {
		return ctrl.Result{}, err
	}
	skips := map[skipKey]string{}
	skip := func(action, ns, reason string) {
		skips[skipKey{action, cfg.kind, src.GetNamespace(), src.GetName(), ns}] = reason
	}
	for _, ns := range denied {
		recordReplicationOutcome(cfg.kind, modeAnnotation, "consent_denied", 1)
		skip(auditConsentDeny, ns, "namespace consent denies source")
	}
	logTargetSync(log, desc, targets)

	if err := validateExcludeAnnotation(src); err != nil {
		reportInvalidAnnotation(log, recorder, src, cfg.kind, "invalid_exclude", "InvalidExclude", AnnotationExcludeNS, err)
		return pauseReplication(ctx, c, log, cfg, desc, src, targets)
	}
	ttl, hasTTL, err := parseReplicaTTL(src)
	if err != nil {
		reportInvalidAnnotation(log, recorder, src, cfg.kind, "invalid_ttl", "InvalidTTL", AnnotationReplicaTTL, err)
		return pauseReplication(ctx, c, log, cfg, desc, src, targets)
	}

	// forceAdopt is only honoured when the operator has explicitly enabled it
	// via --allow-force-adopt. Without the flag the annotation is silently
	// ignored and the conflict path is taken instead.
	forceAdopt := cfg.Opts.AllowForceAdopt && isForceAdopt(src)
	if !cfg.Opts.AllowForceAdopt && isForceAdopt(src) {
		skip(auditForceDeny, "",
			"force-adopt annotation present but --allow-force-adopt is disabled")
	}
	kf := parseKeyFilter(src)

	// If TTL was removed, clear the expiry state recorded on the source.
	if !hasTTL && (src.GetAnnotations()[AnnotationExpiredNamespaces] != "" || src.GetAnnotations()[AnnotationReplacementExpiry] != "") {
		ann := copyStringMap(src.GetAnnotations())
		delete(ann, AnnotationExpiredNamespaces)
		delete(ann, AnnotationReplacementExpiry)
		src.SetAnnotations(ann)
		if err := c.Update(ctx, src); err != nil {
			return ctrl.Result{}, err
		}
		// The update above passes sourceObjectPredicate and re-enqueues this
		// object, so replication proceeds on the next pass.
		return ctrl.Result{}, nil
	}

	expiredNS := parseExpiredNamespaces(src)
	var newlyExpired []string
	var nextExpiry time.Time
	failed := map[string]struct{}{}

	desired := map[string]struct{}{}
	changedCount := 0
	skippedConflicts := 0
	var errs []error

	for _, ns := range targets {
		if _, expired := expiredNS[ns]; hasTTL && expired {
			continue
		}
		desired[ns] = struct{}{}

		target := cfg.newObject()
		target.SetName(src.GetName())
		target.SetNamespace(ns)
		var expiry time.Time
		adopted := false
		op, syncErr := writeReplica(ctx, c, target, func() error {
			if err := ensureManagedOwnership(target, desc, forceAdopt); err != nil {
				return err
			}
			adopted = target.GetResourceVersion() != "" && !isManagedReplica(target)
			// Check the very same object that passed the ownership check.
			// An adopted object starts a fresh TTL, regardless of its annotations.
			if hasTTL {
				if target.GetResourceVersion() == "" {
					// Read the source again. The replica and its source share an
					// informer, so a cache that shows the deletion also shows the
					// deadline saved before it.
					latest := cfg.newObject()
					if err := c.Get(ctx, client.ObjectKeyFromObject(src), latest); err != nil {
						return err
					}
					expiry = parseReplacementExpiry(latest)[ns]
				} else if matchesSource(target, desc.kind, desc.namespace, desc.name) {
					expiry, _ = time.Parse(time.RFC3339, target.GetAnnotations()[AnnotationExpiresAt])
				}
				now := time.Now()
				if expiry.IsZero() {
					expiry = now.Add(ttl).UTC()
				}
				deadline := expiry.Add(replicaTTLGracePeriod)
				if !deadline.After(now) {
					return errReplicaExpired
				}
				if nextExpiry.IsZero() || deadline.Before(nextExpiry) {
					nextExpiry = deadline
				}
			}
			lbls := filteredMetadata(src.GetLabels(), cfg.Opts.effectiveAnnotationDenyPrefixes())
			lbls[LabelManagedBy] = ManagedByValue
			target.SetLabels(lbls)
			target.SetAnnotations(desc.targetAnnotations(src.GetAnnotations(), cfg.Opts.effectiveAnnotationDenyPrefixes()))
			cfg.applyData(src, target, kf)
			if hasTTL {
				target.GetAnnotations()[AnnotationExpiresAt] = expiry.Format(time.RFC3339Nano)
			}
			return nil
		}, func() error {
			if !hasTTL {
				return nil
			}
			pending := parseReplacementExpiry(src)
			if pending[ns].Equal(expiry) {
				return nil
			}
			pending[ns] = expiry
			setReplacementExpiry(src, pending)
			return c.Update(ctx, src)
		})
		if errors.Is(syncErr, errReplicaExpired) {
			// Leave the target unchanged until the source update succeeds.
			newlyExpired = append(newlyExpired, ns)
			continue
		}
		if syncErr != nil {
			failed[ns] = struct{}{}
			if isOwnershipConflict(syncErr) {
				recordReplicationOutcome(cfg.kind, modeAnnotation, "conflict", 1)
				skip(auditConflict, ns, syncErr.Error())
				skippedConflicts++
			} else {
				recordReplicationOutcome(cfg.kind, modeAnnotation, "error", 1)
				log.Error(syncErr, "failed to sync "+cfg.kind+" to target namespace", "namespace", ns)
				errs = append(errs, syncErr)
			}
			continue
		}
		if op != controllerutil.OperationResultNone {
			changedCount++
			action := reconcileActionFromOperationResult(op)
			if action != "" {
				recordReplicationOutcome(cfg.kind, modeAnnotation, "success", 1)
				auditAction := action
				if adopted {
					auditAction = auditAdopt
				}
				auditLog(log, auditAction, modeAnnotation,
					cfg.kind, src.GetNamespace(), src.GetName(), ns, "")
				ReconcileChangesTotal.WithLabelValues(cfg.kind, action).Inc()
			}
		}
	}

	cfg.skips.report(log, modeAnnotation, desc.sourceFrom(), skips)

	// Prune expiredNS of namespaces that no longer exist in the cluster.
	var prunedExpiredNS bool
	for ns := range expiredNS {
		var nsObj corev1.Namespace
		if err := c.Get(ctx, client.ObjectKey{Name: ns}, &nsObj); apierrors.IsNotFound(err) {
			delete(expiredNS, ns)
			prunedExpiredNS = true
		}
	}

	// Keep saved deadlines only for replicas that still have to be recreated.
	pending := parseReplacementExpiry(src)
	savedDeadlines := len(pending)
	for ns := range pending {
		if _, retry := failed[ns]; !retry {
			delete(pending, ns)
		}
	}

	// Persist newly expired namespaces on the source so they are skipped on
	// future reconciles and not recreated.
	if len(newlyExpired) > 0 || prunedExpiredNS || len(pending) != savedDeadlines {
		for _, ns := range newlyExpired {
			expiredNS[ns] = struct{}{}
		}
		ann := copyStringMap(src.GetAnnotations())
		if len(expiredNS) == 0 {
			delete(ann, AnnotationExpiredNamespaces)
		} else {
			ann[AnnotationExpiredNamespaces] = formatNamespaceSet(expiredNS)
		}
		src.SetAnnotations(ann)
		setReplacementExpiry(src, pending)
		if updateErr := c.Update(ctx, src); updateErr != nil {
			// Keep the replica as evidence of expiry across conflicts and retries.
			errs = append(errs, updateErr)
		} else {
			for _, ns := range newlyExpired {
				delete(desired, ns)
				auditLog(log, auditExpire, modeAnnotation, cfg.kind, desc.namespace, desc.name, ns,
					"replica TTL elapsed; namespace marked permanently expired")
			}
		}
	}

	deletedCount, err := cleanupReplicas(ctx, c, log, cfg, desc, desired)
	if err != nil {
		errs = append(errs, err)
	} else {
		changedCount += deletedCount
	}

	if len(errs) == 0 {
		if changedCount > 0 {
			recorder.Eventf(src, nil, corev1.EventTypeNormal, "ReplicationSucceeded", "Reconcile",
				"Applied %d change(s) across %d target namespace(s)", changedCount, len(targets))
		}
		if skippedConflicts > 0 {
			recorder.Eventf(src, nil, corev1.EventTypeNormal, "ReplicationSkipped", "Reconcile",
				"Skipped %d target namespace(s) with pre-existing unmanaged objects", skippedConflicts)
		}
	} else {
		recorder.Eventf(src, nil, corev1.EventTypeWarning, "ReplicationFailed", "Reconcile",
			"Failed to replicate to %d/%d namespace(s)", len(errs), len(targets))
		if skippedConflicts > 0 {
			recorder.Eventf(src, nil, corev1.EventTypeNormal, "ReplicationSkipped", "Reconcile",
				"Skipped %d target namespace(s) with pre-existing unmanaged objects", skippedConflicts)
		}
	}

	result := ctrl.Result{}
	if len(errs) == 0 && selfHealInterval > 0 {
		result.RequeueAfter = selfHealInterval
	}
	// Expiry is independent of the optional self-heal timer. RequeueAfter
	// must be positive even if other targets took us past the deadline.
	if len(errs) == 0 && !nextExpiry.IsZero() {
		untilExpiry := max(time.Until(nextExpiry), time.Nanosecond)
		if result.RequeueAfter == 0 || untilExpiry < result.RequeueAfter {
			result.RequeueAfter = untilExpiry
		}
	}
	return result, errors.Join(errs...)
}

func reportInvalidAnnotation(log logr.Logger, recorder events.EventRecorder, src client.Object, kind, outcome, reason, annotation string, err error) {
	recordReplicationOutcome(kind, modeAnnotation, outcome, 1)
	log.Info("invalid annotation; replication paused until it is fixed", "annotation", annotation, "error", err.Error())
	if recorder != nil {
		recorder.Eventf(src, nil, corev1.EventTypeWarning, reason, "Reconcile",
			"Invalid %s annotation, replication paused: %v", annotation, err)
	}
}

// pauseReplication never writes replicas. It deletes those outside the allowed
// namespaces, so revocation still works, and enforces recorded TTL deadlines.
func pauseReplication[T client.Object](
	ctx context.Context,
	c client.Client,
	log logr.Logger,
	cfg reconcileConfig[T],
	desc sourceDescriptor,
	src T,
	allowed []string,
) (ctrl.Result, error) {
	keep := make(map[string]struct{}, len(allowed))
	for _, ns := range allowed {
		keep[ns] = struct{}{}
	}
	if _, err := cleanupReplicas(ctx, c, log, cfg, desc, keep); err != nil {
		return ctrl.Result{}, err
	}
	if src.GetAnnotations()[AnnotationReplicaTTL] == "" {
		return ctrl.Result{}, nil
	}
	items, err := cfg.listReplicas(ctx, c, cfg.replicaSourceFieldIdx, desc.sourceFrom())
	if err != nil {
		return ctrl.Result{}, err
	}
	now := time.Now()
	recorded := parseExpiredNamespaces(src)
	known := len(recorded)
	var expired []T
	var next time.Duration
	for _, obj := range items {
		if _, ok := keep[obj.GetNamespace()]; !ok || !matchesSource(obj, desc.kind, desc.namespace, desc.name) {
			continue
		}
		expiry, err := time.Parse(time.RFC3339, obj.GetAnnotations()[AnnotationExpiresAt])
		if err != nil {
			continue
		}
		if left := expiry.Add(replicaTTLGracePeriod).Sub(now); left > 0 {
			if next == 0 || left < next {
				next = left
			}
			continue
		}
		expired = append(expired, obj)
		recorded[obj.GetNamespace()] = struct{}{}
	}
	// Record the expiry before deleting the replica that proves it.
	if len(recorded) != known {
		ann := copyStringMap(src.GetAnnotations())
		ann[AnnotationExpiredNamespaces] = formatNamespaceSet(recorded)
		src.SetAnnotations(ann)
		if err := c.Update(ctx, src); err != nil {
			return ctrl.Result{}, err
		}
	}
	for _, obj := range expired {
		if err := safeDelete(ctx, c, obj); err != nil {
			return ctrl.Result{}, err
		}
		auditLog(log, auditExpire, modeAnnotation, cfg.kind, desc.namespace, desc.name, obj.GetNamespace(),
			"replica TTL elapsed; namespace marked permanently expired")
		CleanupDeletesTotal.WithLabelValues(cfg.kind).Inc()
		ReconcileChangesTotal.WithLabelValues(cfg.kind, "delete").Inc()
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// cleanupReplicas deletes all replicas for a given source that are not in the
// desired set. Pass nil desired to delete all replicas (for finalizer cleanup).
func cleanupReplicas[T client.Object](
	ctx context.Context,
	c client.Client,
	log logr.Logger,
	cfg reconcileConfig[T],
	desc sourceDescriptor,
	keep map[string]struct{},
) (int, error) {
	items, err := cfg.listReplicas(ctx, c, cfg.replicaSourceFieldIdx, desc.sourceFrom())
	if err != nil {
		return 0, err
	}

	deleted := 0
	for _, obj := range items {
		if !matchesSource(obj, desc.kind, desc.namespace, desc.name) {
			continue
		}
		if keep != nil {
			if _, ok := keep[obj.GetNamespace()]; ok {
				continue
			}
		}
		auditLog(log, auditCleanup, modeAnnotation,
			cfg.kind, desc.namespace, desc.name, obj.GetNamespace(),
			"replica no longer in desired set; deleting")
		if err := safeDelete(ctx, c, obj); err != nil {
			return deleted, err
		}
		deleted++
	}
	if deleted > 0 {
		CleanupDeletesTotal.WithLabelValues(cfg.kind).Add(float64(deleted))
		ReconcileChangesTotal.WithLabelValues(cfg.kind, "delete").Add(float64(deleted))
	}
	return deleted, nil
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	AnnotationReplicateTo         = "spillway.kroy.io/replicate-to"
	AnnotationReplicateToMatching = "spillway.kroy.io/replicate-to-matching"
	AnnotationExcludeNS           = "spillway.kroy.io/exclude-namespaces"

	// AnnotationForceAdopt on a source Secret or ConfigMap tells spillway to
	// overwrite pre-existing objects in target namespaces even if they were not
	// previously managed by spillway.
	AnnotationForceAdopt = "spillway.kroy.io/force-adopt"

	// AnnotationIncludeKeys whitelists which data keys are copied into replicas.
	// Mutually exclusive with AnnotationExcludeKeys; include takes precedence.
	AnnotationIncludeKeys = "spillway.kroy.io/include-keys"

	// AnnotationExcludeKeys blacklists specific data keys from replicas.
	AnnotationExcludeKeys = "spillway.kroy.io/exclude-keys"

	// AnnotationReplicaTTL sets a lifetime for replicas (Go duration, e.g. "24h").
	// Replicas are deleted once the TTL expires from their creation time and
	// are NOT automatically recreated.
	AnnotationReplicaTTL = "spillway.kroy.io/replica-ttl"

	// AnnotationExpiresAt is stamped on replicas at creation time when the source
	// carries AnnotationReplicaTTL. RFC3339 timestamp.
	AnnotationExpiresAt = "spillway.kroy.io/expires-at"

	// AnnotationExpiredNamespaces is maintained by the controller on source objects.
	// It records the namespaces where replicas have permanently expired (TTL elapsed).
	// The controller skips these namespaces on future reconciles. Remove a namespace
	// from this annotation (or clear it entirely) to re-enable replication there.
	AnnotationExpiredNamespaces = "spillway.kroy.io/expired-namespaces"

	// AnnotationReplacementExpiry is maintained by the controller on source
	// objects. It holds "namespace=deadline" pairs while a TTL replica is being
	// replaced, so a failed create cannot restart the TTL.
	AnnotationReplacementExpiry = "spillway.kroy.io/replacement-expiry"

	AnnotationManagedBy  = "spillway.kroy.io/managed-by"
	AnnotationSourceFrom = "spillway.kroy.io/source-from"

	// AnnotationProfileRef is set on replicas created by a SpillwayProfile.
	// Value is "<profile-namespace>/<profile-name>". Used for profile-scoped
	// cleanup and to distinguish profile replicas from annotation-based ones.
	AnnotationProfileRef = "spillway.kroy.io/profile-ref"

	// LabelManagedBy is the same key as AnnotationManagedBy, set as a label
	// on replica objects so cleanup can use a label-filtered List.
	LabelManagedBy = "spillway.kroy.io/managed-by"

	ManagedByValue = "spillway"
	FinalizerName  = "spillway.kroy.io/finalizer"

	// AnnotationAcceptFrom on a Namespace opts it in to receiving replicas
	// only from whitelisted sources. Absent = accept all (backward compatible).
	// Values: comma-separated Kind/namespace/name entries.
	// Use "all" or "*" to explicitly accept from everywhere.
	AnnotationAcceptFrom = "spillway.kroy.io/accept-from"

	secretReplicaSourceFieldIdx    = "spillway.kroy.io/index.secret-source-from"
	configMapReplicaSourceFieldIdx = "spillway.kroy.io/index.configmap-source-from"
	secretSourceTargetingFieldIdx  = "spillway.kroy.io/index.secret-has-targeting"
	cmSourceTargetingFieldIdx      = "spillway.kroy.io/index.configmap-has-targeting"
	secretProfileRefFieldIdx       = "spillway.kroy.io/index.secret-profile-ref"
	configMapProfileRefFieldIdx    = "spillway.kroy.io/index.configmap-profile-ref"
)

// defaultProtectedNamespaces is the fallback when no Options are provided.
// Production deployments should configure this via --protected-namespaces.
var defaultProtectedNamespaces = map[string]struct{}{
	"kube-system": {},
}

// ---------------------------------------------------------------------------
// Target selector
// ---------------------------------------------------------------------------

type targetSelector struct {
	all   bool
	exact map[string]struct{}
	globs []string
}

func parseTargetSelector(raw string) targetSelector {
	return buildTargetSelector(strings.Split(raw, ","))
}

func buildTargetSelector(names []string) targetSelector {
	sel := targetSelector{exact: map[string]struct{}{}}
	for _, part := range names {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		switch {
		case token == "all" || token == "*":
			sel.all = true
		case strings.Contains(token, "*"):
			sel.globs = append(sel.globs, token)
		default:
			sel.exact[token] = struct{}{}
		}
	}
	sort.Strings(sel.globs)
	return sel
}

// namespaceToken matches a namespace name or a "*" glob over names.
var namespaceToken = regexp.MustCompile(`^[a-z0-9*-]+$`)

// validateExcludeTokens rejects entries that can never match a namespace. An
// ignored exclusion would expose data to the namespace it was meant to shield.
func validateExcludeTokens(names []string) error {
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" && !namespaceToken.MatchString(name) {
			return fmt.Errorf("%q is not a namespace name or a pattern using only \"*\"", name)
		}
	}
	return nil
}

func (s targetSelector) empty() bool {
	return !s.all && len(s.exact) == 0 && len(s.globs) == 0
}

func (s targetSelector) matchesNamespace(name string) bool {
	if s.all {
		return true
	}
	if _, ok := s.exact[name]; ok {
		return true
	}
	for _, pattern := range s.globs {
		ok, err := path.Match(pattern, name)
		if err == nil && ok {
			return true
		}
	}
	return false
}

func (s targetSelector) hasExact(name string) bool {
	_, ok := s.exact[name]
	return ok
}

// ---------------------------------------------------------------------------
// Key filter (include-keys / exclude-keys)
// ---------------------------------------------------------------------------

// keyFilter projects source data onto replicas. An empty filter copies all keys.
type keyFilter struct {
	include map[string]struct{} // non-nil → whitelist
	exclude map[string]struct{} // non-nil → blacklist (ignored when include set)
}

func (f keyFilter) empty() bool {
	return f.include == nil && len(f.exclude) == 0
}

func (f keyFilter) applyString(in map[string]string) map[string]string {
	if f.empty() {
		return copyStringMap(in)
	}
	out := make(map[string]string)
	for k, v := range in {
		if f.include != nil {
			if _, ok := f.include[k]; !ok {
				continue
			}
		} else if _, ok := f.exclude[k]; ok {
			continue
		}
		out[k] = v
	}
	return out
}

func (f keyFilter) applyBytes(in map[string][]byte) map[string][]byte {
	if f.empty() {
		return copyByteMap(in)
	}
	out := make(map[string][]byte)
	for k, v := range in {
		if f.include != nil {
			if _, ok := f.include[k]; !ok {
				continue
			}
		} else if _, ok := f.exclude[k]; ok {
			continue
		}
		if v == nil {
			out[k] = nil
			continue
		}
		cp := make([]byte, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

// projectSecretData applies a key filter to Secret data and normalises the
// replica type when projecting only part of a typed Secret payload.
func projectSecretData(srcType corev1.SecretType, data map[string][]byte, kf keyFilter) (corev1.SecretType, map[string][]byte) {
	projected := kf.applyBytes(data)
	has := func(key string) bool {
		_, ok := projected[key]
		return ok
	}
	valid := true
	switch srcType {
	case corev1.SecretTypeTLS:
		valid = has(corev1.TLSCertKey) && has(corev1.TLSPrivateKeyKey)
	case corev1.SecretTypeBasicAuth:
		valid = has(corev1.BasicAuthUsernameKey) || has(corev1.BasicAuthPasswordKey)
	case corev1.SecretTypeSSHAuth:
		valid = has(corev1.SSHAuthPrivateKey)
	case corev1.SecretTypeDockerConfigJson:
		valid = has(corev1.DockerConfigJsonKey)
	case corev1.SecretTypeDockercfg:
		valid = has(corev1.DockerConfigKey)
	case corev1.SecretTypeServiceAccountToken:
		// Kubernetes owns this type: it deletes copies without a matching
		// ServiceAccount and issues new tokens into copies that have one.
		valid = false
	}
	if !valid {
		return corev1.SecretTypeOpaque, projected
	}
	return srcType, projected
}

func parseKeyFilter(obj metav1.Object) keyFilter {
	ann := obj.GetAnnotations()
	if raw, present := ann[AnnotationIncludeKeys]; present {
		return keyFilter{include: parseKeySet(raw)}
	}
	if raw := ann[AnnotationExcludeKeys]; raw != "" {
		return keyFilter{exclude: parseKeySet(raw)}
	}
	return keyFilter{}
}

func keyFilterFromLists(include, exclude []string) keyFilter {
	if len(include) > 0 {
		m := make(map[string]struct{}, len(include))
		for _, k := range include {
			if k = strings.TrimSpace(k); k != "" {
				m[k] = struct{}{}
			}
		}
		return keyFilter{include: m}
	}
	if len(exclude) > 0 {
		m := make(map[string]struct{}, len(exclude))
		for _, k := range exclude {
			if k = strings.TrimSpace(k); k != "" {
				m[k] = struct{}{}
			}
		}
		return keyFilter{exclude: m}
	}
	return keyFilter{}
}

func parseKeySet(raw string) map[string]struct{} {
	m := map[string]struct{}{}
	for _, k := range strings.Split(raw, ",") {
		if k = strings.TrimSpace(k); k != "" {
			m[k] = struct{}{}
		}
	}
	return m
}

// ---------------------------------------------------------------------------
// Replica TTL
// ---------------------------------------------------------------------------

// parseReplicaTTL reads the replica-ttl annotation from a source object. The
// bool reports whether a TTL is set, which stays true when its value is invalid.
func parseReplicaTTL(obj metav1.Object) (time.Duration, bool, error) {
	raw := obj.GetAnnotations()[AnnotationReplicaTTL]
	if raw == "" {
		return 0, false, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, true, err
	}
	if d <= 0 {
		return 0, true, fmt.Errorf("duration %q must be positive", raw)
	}
	return d, true, nil
}

// parseExpiredNamespaces returns the set of namespaces recorded in the
// AnnotationExpiredNamespaces annotation on a source object.
func parseExpiredNamespaces(obj metav1.Object) map[string]struct{} {
	raw := obj.GetAnnotations()[AnnotationExpiredNamespaces]
	if raw == "" {
		return map[string]struct{}{}
	}
	m := map[string]struct{}{}
	for _, ns := range strings.Split(raw, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			m[ns] = struct{}{}
		}
	}
	return m
}

// formatNamespaceSet serialises a namespace set as a sorted comma-separated string.
func formatNamespaceSet(m map[string]struct{}) string {
	ns := make([]string, 0, len(m))
	for n := range m {
		ns = append(ns, n)
	}
	sort.Strings(ns)
	return strings.Join(ns, ",")
}

// replicaTTLGracePeriod is added to the expires-at time before comparing with
// the current clock, providing a buffer for clock skew between nodes.
const replicaTTLGracePeriod = 5 * time.Second

// errReplicaExpired stops a write whose TTL deadline has already passed.
var errReplicaExpired = errors.New("replica TTL elapsed")

// parseReplacementExpiry returns the saved deadlines by namespace. Malformed
// entries are dropped.
func parseReplacementExpiry(obj metav1.Object) map[string]time.Time {
	m := map[string]time.Time{}
	for _, part := range strings.Split(obj.GetAnnotations()[AnnotationReplacementExpiry], ",") {
		ns, raw, _ := strings.Cut(strings.TrimSpace(part), "=")
		if t, err := time.Parse(time.RFC3339, raw); err == nil && ns != "" {
			m[ns] = t
		}
	}
	return m
}

func setReplacementExpiry(obj metav1.Object, m map[string]time.Time) {
	ann := copyStringMap(obj.GetAnnotations())
	if len(m) == 0 {
		delete(ann, AnnotationReplacementExpiry)
	} else {
		if ann == nil {
			ann = map[string]string{}
		}
		parts := make([]string, 0, len(m))
		for ns, t := range m {
			parts = append(parts, ns+"="+t.UTC().Format(time.RFC3339Nano))
		}
		sort.Strings(parts)
		ann[AnnotationReplacementExpiry] = strings.Join(parts, ",")
	}
	obj.SetAnnotations(ann)
}

// ---------------------------------------------------------------------------
// Namespace consent (accept-from)
// ---------------------------------------------------------------------------

// checkNamespaceConsentWithKind returns true if the target namespace consents
// to receiving replicas from the given source kind/namespace/name.
//
// Supported formats for the AnnotationAcceptFrom value (comma-separated):
//   - Absent annotation        → accept all when denyByDefault is false;
//     deny all when denyByDefault is true (require-namespace-consent mode or
//     a protected namespace).
//   - Empty value              → deny all.
//   - "all" or "*"             → explicitly accept all.
//   - "Kind/namespace/name"    → match on kind, namespace, and name; each
//     segment supports the "*" wildcard (e.g. "Secret/platform/*" or
//     "*/ops/shared-token" or "*/*/*").
//
// When srcKind is empty the kind segment is matched permissively.
func checkNamespaceConsentWithKind(ns *corev1.Namespace, srcKind, srcNamespace, srcName string, denyByDefault bool) bool {
	if ns == nil {
		return !denyByDefault
	}
	raw, present := ns.GetAnnotations()[AnnotationAcceptFrom]
	if !present {
		// No annotation: honour the configured default consent mode.
		return !denyByDefault
	}
	for _, token := range strings.Split(raw, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		// Global wildcard shortcuts.
		if token == "all" || token == "*" {
			return true
		}
		// "Kind/namespace/name" format (each segment may be "*").
		parts := strings.SplitN(token, "/", 3)
		if len(parts) != 3 {
			// Unrecognised format — skip this token.
			continue
		}
		kindPat, nsPat, namePat := parts[0], parts[1], parts[2]

		kindMatch := kindPat == "*" || srcKind == "" || kindPat == srcKind
		nsMatch := nsPat == "*" || nsPat == srcNamespace
		nameMatch := namePat == "*" || srcName == "" || namePat == srcName

		if kindMatch && nsMatch && nameMatch {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Namespace resolution
// ---------------------------------------------------------------------------

func resolveTargetNamespaces(
	ctx context.Context,
	c client.Client,
	include targetSelector,
	exclude targetSelector,
	matchingSel labels.Selector,
	sourceKind string,
	sourceNamespace string,
	sourceName string,
	opts Options,
) ([]string, error) {
	targets, _, err := resolveConsentingNamespaces(ctx, c, include, exclude, matchingSel, sourceKind, sourceNamespace, sourceName, opts)
	return targets, err
}

// resolveConsentingNamespaces also returns the targeted namespaces that refuse
// the source.
func resolveConsentingNamespaces(
	ctx context.Context,
	c client.Client,
	include targetSelector,
	exclude targetSelector,
	matchingSel labels.Selector,
	sourceKind string,
	sourceNamespace string,
	sourceName string,
	opts Options,
) (targets, denied []string, err error) {
	candidates, err := resolveNamespaceCandidates(ctx, c, include, exclude, matchingSel, sourceNamespace, opts)
	if err != nil {
		return nil, nil, err
	}
	for _, ns := range candidates {
		if checkNamespaceConsentWithKind(ns, sourceKind, sourceNamespace, sourceName, opts.requiresConsent(ns.Name)) {
			targets = append(targets, ns.Name)
		} else {
			denied = append(denied, ns.Name)
		}
	}
	sort.Strings(targets)
	sort.Strings(denied)
	return targets, denied, nil
}

// Keep the namespace snapshot used for selection so profiles can evaluate
// per-source consent without fetching every matching namespace a second time.
func resolveNamespaceCandidates(
	ctx context.Context,
	c client.Client,
	include, exclude targetSelector,
	matchingSel labels.Selector,
	sourceNamespace string,
	opts Options,
) ([]*corev1.Namespace, error) {
	var out []*corev1.Namespace
	if !include.all && len(include.globs) == 0 && matchingSel == nil {
		for name := range include.exact {
			if name == sourceNamespace || exclude.matchesNamespace(name) {
				continue
			}
			var ns corev1.Namespace
			if err := c.Get(ctx, types.NamespacedName{Name: name}, &ns); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, err
			}
			if !ns.DeletionTimestamp.IsZero() {
				continue
			}
			out = append(out, &ns)
		}
		return out, nil
	}

	var nsList corev1.NamespaceList
	if err := c.List(ctx, &nsList); err != nil {
		return nil, err
	}
	protected := opts.effectiveProtectedNamespaces()
	for i := range nsList.Items {
		ns := &nsList.Items[i]
		if namespaceMatchesTargeting(ns, include, exclude, matchingSel, sourceNamespace, protected) {
			out = append(out, ns)
		}
	}
	return out, nil
}

func namespaceMatchesTargeting(
	ns *corev1.Namespace,
	include targetSelector,
	exclude targetSelector,
	matchingSel labels.Selector,
	sourceNamespace string,
	protectedNS map[string]struct{},
) bool {
	// A terminating namespace rejects new objects.
	if ns == nil || !ns.DeletionTimestamp.IsZero() {
		return false
	}
	nsName := ns.Name
	if nsName == sourceNamespace {
		return false
	}

	nameMatch := include.matchesNamespace(nsName)
	labelMatch := matchingSel != nil && matchingSel.Matches(labels.Set(ns.Labels))
	if !nameMatch && !labelMatch {
		return false
	}
	if len(protectedNS) == 0 {
		protectedNS = defaultProtectedNamespaces
	}
	if _, protected := protectedNS[nsName]; protected && !include.hasExact(nsName) && !labelMatch {
		return false
	}
	if exclude.matchesNamespace(nsName) {
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// Map copy helpers
// ---------------------------------------------------------------------------

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyByteMap(in map[string][]byte) map[string][]byte {
	if len(in) == 0 {
		return map[string][]byte{}
	}
	out := make(map[string][]byte, len(in))
	for k, v := range in {
		if v == nil {
			out[k] = nil
			continue
		}
		cp := make([]byte, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

// filteredMetadata copies source annotations or labels onto replicas, stripping:
//   - all spillway.kroy.io/* control keys
//   - any key that starts with a prefix in denyPrefixes
//
// This prevents policy engine, injector, and workload controller metadata
// from leaking across namespace boundaries via replicas. Pass nil denyPrefixes
// to use only the built-in spillway prefix filter (legacy behaviour).
func filteredMetadata(source map[string]string, denyPrefixes []string) map[string]string {
	out := map[string]string{}
	for k, v := range source {
		if strings.HasPrefix(k, "spillway.kroy.io/") {
			continue
		}
		denied := false
		for _, pfx := range denyPrefixes {
			if strings.HasPrefix(k, pfx) {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		out[k] = v
	}
	return out
}

// ---------------------------------------------------------------------------
// Replica identity helpers
// ---------------------------------------------------------------------------

func isManagedReplica(obj metav1.Object) bool {
	return obj.GetAnnotations()[AnnotationManagedBy] == ManagedByValue
}

func matchesSource(obj metav1.Object, kind, namespace, name string) bool {
	ann := obj.GetAnnotations()
	return isManagedReplica(obj) && !isProfileReplica(obj) &&
		ann[AnnotationSourceFrom] == sourceFromValue(kind, namespace, name)
}

// isReplicaOnly reports whether the controller must leave the object alone as a
// source. Replicas never carry the finalizer. An object with both was an active
// source before it was marked as managed, and still has to be released.
func isReplicaOnly(obj client.Object) bool {
	return isManagedReplica(obj) && !controllerutil.ContainsFinalizer(obj, FinalizerName)
}

// isProfileReplica returns true for replicas created by a SpillwayProfile.
func isProfileReplica(obj metav1.Object) bool {
	return obj.GetAnnotations()[AnnotationProfileRef] != ""
}

// ---------------------------------------------------------------------------
// Finalizer helpers
// ---------------------------------------------------------------------------

func ensureFinalizer(obj client.Object) bool {
	if controllerutil.ContainsFinalizer(obj, FinalizerName) {
		return false
	}
	controllerutil.AddFinalizer(obj, FinalizerName)
	return true
}

func removeFinalizer(obj client.Object) bool {
	if !controllerutil.ContainsFinalizer(obj, FinalizerName) {
		return false
	}
	controllerutil.RemoveFinalizer(obj, FinalizerName)
	return true
}

// The cache can lag behind the API server. Never delete a replacement object
// or a replica whose ownership changed since it was listed.
func safeDelete(ctx context.Context, c client.Client, obj client.Object) error {
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	preconditions := client.Preconditions{UID: &uid, ResourceVersion: &rv}
	if err := c.Delete(ctx, obj, preconditions); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Source descriptor
// ---------------------------------------------------------------------------

type sourceDescriptor struct {
	kind      string
	namespace string
	name      string
}

func (d sourceDescriptor) targetAnnotations(sourceAnnotations map[string]string, denyPrefixes []string) map[string]string {
	ann := filteredMetadata(sourceAnnotations, denyPrefixes)
	ann[AnnotationManagedBy] = ManagedByValue
	ann[AnnotationSourceFrom] = d.sourceFrom()
	return ann
}

func (d sourceDescriptor) sourceKey() string {
	return fmt.Sprintf("%s/%s %s", d.namespace, d.name, d.kind)
}

func (d sourceDescriptor) sourceFrom() string {
	return sourceFromValue(d.kind, d.namespace, d.name)
}

func sourceFromValue(kind, namespace, name string) string {
	return fmt.Sprintf("%s/%s/%s", kind, namespace, name)
}

// parseSourceFrom extracts (namespace, name) from an AnnotationSourceFrom value
// of the form "Kind/namespace/name".
func parseSourceFrom(kind, raw string) (namespace, name string, ok bool) {
	prefix := kind + "/"
	if !strings.HasPrefix(raw, prefix) {
		return "", "", false
	}
	rest := raw[len(prefix):]
	idx := strings.IndexByte(rest, '/')
	if idx <= 0 || idx == len(rest)-1 {
		return "", "", false
	}
	return rest[:idx], rest[idx+1:], true
}

// ---------------------------------------------------------------------------
// Logging
// ---------------------------------------------------------------------------

func logTargetSync(log logr.Logger, desc sourceDescriptor, targets []string) {
	log.V(1).Info("reconciling replication targets", "source", desc.sourceKey(), "targets", targets)
}

// ---------------------------------------------------------------------------
// Replica remap (annotation-based delete → source reconcile)
// ---------------------------------------------------------------------------

func sourceRequestsFromManagedReplica(log logr.Logger, obj client.Object, kind, eventName string) []reconcile.Request {
	if obj == nil {
		log.V(1).Info("replica remap failed: nil object", "kind", kind, "event", eventName)
		ReplicaRemapFailuresTotal.WithLabelValues(kind, "nil_object").Inc()
		return nil
	}

	ann := obj.GetAnnotations()
	if ann[AnnotationManagedBy] != ManagedByValue {
		return nil
	}

	ns, name, ok := parseSourceFrom(kind, ann[AnnotationSourceFrom])
	if !ok {
		log.V(1).Info(
			"replica remap failed: malformed source annotation",
			"kind", kind,
			"event", eventName,
			"namespace", obj.GetNamespace(),
			"name", obj.GetName(),
			"annotation", ann[AnnotationSourceFrom],
		)
		ReplicaRemapFailuresTotal.WithLabelValues(kind, "malformed_source_from").Inc()
		return nil
	}

	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
}

func enqueueReplicaDeleteSourceRemap(
	ctx context.Context,
	log logr.Logger,
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
	kind string,
	evt event.TypedDeleteEvent[client.Object],
) {
	reqs := sourceRequestsFromManagedReplica(log, evt.Object, kind, "delete")
	if len(reqs) == 0 {
		return
	}
	for _, req := range reqs {
		q.Add(req)
	}
	if evt.DeleteStateUnknown {
		log.V(1).Info("replica delete remapped from tombstone", "kind", kind, "requests", len(reqs))
	}
	_ = ctx
}

// enqueueProfileFromReplicaDelete maps a profile-replica delete event back to
// the owning SpillwayProfile so it can recreate the replica.
func enqueueProfileFromReplicaDelete(
	ctx context.Context,
	log logr.Logger,
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
	evt event.TypedDeleteEvent[client.Object],
) {
	obj := evt.Object
	if obj == nil {
		return
	}
	ref := obj.GetAnnotations()[AnnotationProfileRef]
	if ref == "" {
		return
	}
	idx := strings.IndexByte(ref, '/')
	if idx <= 0 || idx == len(ref)-1 {
		log.V(1).Info("profile replica remap failed: malformed profile-ref", "ref", ref)
		return
	}
	q.Add(reconcile.Request{NamespacedName: types.NamespacedName{
		Namespace: ref[:idx],
		Name:      ref[idx+1:],
	}})
	_ = ctx
}

// ---------------------------------------------------------------------------
// Predicates
// ---------------------------------------------------------------------------

func sourceObjectPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return e.Object != nil && !isReplicaOnly(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			// A profile also needs to drop a source that became a replica.
			return e.ObjectNew != nil && (!isReplicaOnly(e.ObjectNew) ||
				(e.ObjectOld != nil && !isManagedReplica(e.ObjectOld)))
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return e.Object != nil && !isManagedReplica(e.Object)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return e.Object != nil && !isManagedReplica(e.Object)
		},
	}
}

// managedReplicaDeleteOnlyPredicate fires only on annotation-based replica
// deletes (not profile replicas — those are handled by profileReplicaDeleteOnlyPredicate).
func managedReplicaDeleteOnlyPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(event.UpdateEvent) bool { return false },
		DeleteFunc: func(e event.DeleteEvent) bool {
			return e.Object != nil && isManagedReplica(e.Object) && !isProfileReplica(e.Object)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// profileReplicaDeleteOnlyPredicate fires only on profile-managed replica deletes.
func profileReplicaDeleteOnlyPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(event.UpdateEvent) bool { return false },
		DeleteFunc: func(e event.DeleteEvent) bool {
			return e.Object != nil && isProfileReplica(e.Object)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func namespaceEventPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			_, ok := e.Object.(*corev1.Namespace)
			return ok
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNS, okOld := e.ObjectOld.(*corev1.Namespace)
			newNS, okNew := e.ObjectNew.(*corev1.Namespace)
			if !okOld || !okNew {
				return false
			}
			return !maps.Equal(oldNS.Labels, newNS.Labels) || !maps.Equal(oldNS.Annotations, newNS.Annotations)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// ---------------------------------------------------------------------------
// Source annotation helpers
// ---------------------------------------------------------------------------

func namespaceChangeAffectsSource(obj metav1.Object, ns *corev1.Namespace, protectedNS map[string]struct{}) (bool, error) {
	include := listTargetSelector(obj)
	exclude := listExcludeSelector(obj)
	matchingSel, err := listMatchingSelector(obj)
	if err != nil {
		return false, err
	}
	if include.empty() && matchingSel == nil {
		return false, nil
	}
	return namespaceMatchesTargeting(ns, include, exclude, matchingSel, obj.GetNamespace(), protectedNS), nil
}

func replicaSourceFieldIndexValue(obj metav1.Object) []string {
	if obj == nil {
		return nil
	}
	if obj.GetAnnotations()[AnnotationManagedBy] != ManagedByValue {
		return nil
	}
	v := obj.GetAnnotations()[AnnotationSourceFrom]
	if v == "" {
		return nil
	}
	return []string{v}
}

func profileRefFieldIndexValue(obj metav1.Object) []string {
	if obj == nil {
		return nil
	}
	v := obj.GetAnnotations()[AnnotationProfileRef]
	if v == "" {
		return nil
	}
	return []string{v}
}

// ---------------------------------------------------------------------------
// Field index registration
// ---------------------------------------------------------------------------

func registerSecretReplicaIndex(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &corev1.Secret{}, secretReplicaSourceFieldIdx, func(obj client.Object) []string {
		s, ok := obj.(*corev1.Secret)
		if !ok {
			return nil
		}
		return replicaSourceFieldIndexValue(s)
	})
}

func registerSecretSourceTargetingIndex(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &corev1.Secret{}, secretSourceTargetingFieldIdx, func(obj client.Object) []string {
		s, ok := obj.(*corev1.Secret)
		if !ok {
			return nil
		}
		if sourceHasTargeting(s) {
			return []string{"true"}
		}
		return nil
	})
}

func registerConfigMapReplicaIndex(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &corev1.ConfigMap{}, configMapReplicaSourceFieldIdx, func(obj client.Object) []string {
		cm, ok := obj.(*corev1.ConfigMap)
		if !ok {
			return nil
		}
		return replicaSourceFieldIndexValue(cm)
	})
}

func registerConfigMapSourceTargetingIndex(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &corev1.ConfigMap{}, cmSourceTargetingFieldIdx, func(obj client.Object) []string {
		cm, ok := obj.(*corev1.ConfigMap)
		if !ok {
			return nil
		}
		if sourceHasTargeting(cm) {
			return []string{"true"}
		}
		return nil
	})
}

func registerSecretProfileRefIndex(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &corev1.Secret{}, secretProfileRefFieldIdx, func(obj client.Object) []string {
		s, ok := obj.(*corev1.Secret)
		if !ok {
			return nil
		}
		return profileRefFieldIndexValue(s)
	})
}

func registerConfigMapProfileRefIndex(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &corev1.ConfigMap{}, configMapProfileRefFieldIdx, func(obj client.Object) []string {
		cm, ok := obj.(*corev1.ConfigMap)
		if !ok {
			return nil
		}
		return profileRefFieldIndexValue(cm)
	})
}

// ---------------------------------------------------------------------------
// Misc helpers
// ---------------------------------------------------------------------------

func reconcileActionFromOperationResult(op controllerutil.OperationResult) string {
	switch op {
	case controllerutil.OperationResultCreated:
		return "create"
	case controllerutil.OperationResultUpdated, controllerutil.OperationResultUpdatedStatus, controllerutil.OperationResultUpdatedStatusOnly:
		return "update"
	default:
		return ""
	}
}

func ptrBool(in *bool) *bool {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func listTargetSelector(obj metav1.Object) targetSelector {
	return parseTargetSelector(obj.GetAnnotations()[AnnotationReplicateTo])
}

func listMatchingSelector(obj metav1.Object) (labels.Selector, error) {
	// labels.Parse reads a blank selector as "every namespace".
	raw := strings.TrimSpace(obj.GetAnnotations()[AnnotationReplicateToMatching])
	if raw == "" {
		return nil, nil
	}
	return labels.Parse(raw)
}

func listExcludeSelector(obj metav1.Object) targetSelector {
	return parseTargetSelector(obj.GetAnnotations()[AnnotationExcludeNS])
}

func validateExcludeAnnotation(obj metav1.Object) error {
	return validateExcludeTokens(strings.Split(obj.GetAnnotations()[AnnotationExcludeNS], ","))
}

func isForceAdopt(obj metav1.Object) bool {
	return obj.GetAnnotations()[AnnotationForceAdopt] == "true"
}

func sourceHasTargeting(obj metav1.Object) bool {
	if obj == nil || isManagedReplica(obj) {
		return false
	}
	ann := obj.GetAnnotations()
	return strings.TrimSpace(ann[AnnotationReplicateTo]) != "" ||
		strings.TrimSpace(ann[AnnotationReplicateToMatching]) != ""
}

func ensureManagedOwnership(obj client.Object, desc sourceDescriptor, forceAdopt bool) error {
	if obj.GetUID() == "" && obj.GetResourceVersion() == "" {
		return nil
	}
	if matchesSource(obj, desc.kind, desc.namespace, desc.name) {
		return nil
	}
	// Force adoption only applies to unmanaged objects. Taking an active
	// source would also strand its replicas and finalizer.
	if forceAdopt && !isManagedReplica(obj) && !isProfileReplica(obj) &&
		!sourceHasTargeting(obj) && !controllerutil.ContainsFinalizer(obj, FinalizerName) {
		return nil
	}
	return ownershipConflictError{
		objType:   fmt.Sprintf("%T", obj),
		namespace: obj.GetNamespace(),
		name:      obj.GetName(),
		sourceKey: desc.sourceKey(),
	}
}

func matchesProfile(obj metav1.Object, profileRef string) bool {
	ann := obj.GetAnnotations()
	return isManagedReplica(obj) && ann[AnnotationProfileRef] == profileRef && ann[AnnotationSourceFrom] == ""
}

func ensureProfileOwnership(obj metav1.Object, objType, profileRef string) error {
	if obj.GetUID() == "" && obj.GetResourceVersion() == "" {
		return nil
	}
	if matchesProfile(obj, profileRef) {
		return nil
	}
	return ownershipConflictError{
		objType:   objType,
		namespace: obj.GetNamespace(),
		name:      obj.GetName(),
		sourceKey: "profile " + profileRef,
	}
}

type ownershipConflictError struct {
	objType   string
	namespace string
	name      string
	sourceKey string
}

func (e ownershipConflictError) Error() string {
	return fmt.Sprintf(
		"refusing to overwrite existing %s %s/%s that is not managed by spillway for source %s",
		e.objType, e.namespace, e.name, e.sourceKey,
	)
}

func isOwnershipConflict(err error) bool {
	var target ownershipConflictError
	return errors.As(err, &target)
}

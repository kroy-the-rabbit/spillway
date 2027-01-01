# Upgrading

This page covers the move to 1.0 and what you can rely on across the 1.x line.

## Upgrading to 1.0

Version 1.0 stores profiles at `spillway.kroy.io/v1`. Existing profiles can be migrated in place.

1. Upgrade the chart as usual (`helm upgrade ... --version "${VERSION}"` with the 1.0 release version). The chart installs the CRD with both `v1` (storage) and `v1alpha1` (served, deprecated). Existing `SpillwayProfile` objects keep working; the API server converts between the two versions without a webhook because the schemas are identical.
2. Update your manifests and GitOps sources from `apiVersion: spillway.kroy.io/v1alpha1` to `spillway.kroy.io/v1`. Until you do, `kubectl` prints a deprecation warning on every apply.
3. Migrate stored objects so `v1alpha1` can be dropped later:
   ```bash
   hack/migrate-storage-version.sh
   ```
   It rewrites every profile at the `v1` storage version and sets the CRD's `status.storedVersions` to `["v1"]`. The script stops on read errors, write failures, or concurrent changes to the CRD. Resolve the error and rerun it safely.

Rolling back to 0.6.x after step 3 requires re-adding `v1alpha1` to the CRD, so run step 3 once you are satisfied with 1.0.

### Check replica behavior before upgrading

- Remove any blank `include-keys` annotations intended to copy every key. A blank annotation now selects zero keys.
- Point profiles at the original Secret or ConfigMap. Profiles skip sources that are themselves Spillway replicas and clean up their downstream copies.
- Review projected typed Secrets and immutable replicas. If the projected Secret type or immutable data changes, Spillway replaces the managed replica. Clients must tolerate a brief absence and a new UID.
- Add `accept-from` to protected namespaces (`kube-system` by default) that should keep their replicas. Without a matching annotation, Spillway deletes replicas there.
- Find sources with an invalid `replica-ttl` (for example `7d`) or an `exclude-namespaces` pattern using anything but `*`. They were ignored before and now pause replication.
- Check namespaces with an empty `accept-from`. It now accepts nothing. Remove the annotation to accept everything.
- Check labels that replicas need. Labels with a [denied prefix](operations.md#annotation-filtering), such as `argocd.argoproj.io/`, are no longer copied and are removed from existing replicas.
- Check alerts and health checks on profiles. `Ready` is now `False` when a source is missing or a target holds an object the profile does not own.
- Check numeric Helm overrides. `controller.selfHealInterval=0` disables fallback reconciliation, and `podDisruptionBudget.maxUnavailable=0` prevents voluntary disruptions.

## Compatibility promise (1.x)

From the 1.0 release, the following are stable for the whole 1.x line. Changes to them are additive only; anything removed goes through at least one minor release of deprecation warnings first.

- **Annotations** under `spillway.kroy.io/` listed in the [annotation reference](annotations.md#reference): names, value syntax, and semantics.
- **`SpillwayProfile` `spillway.kroy.io/v1`**: the schema and reconciliation semantics. `v1alpha1` is served and marked deprecated; it is removed no earlier than 1.2.
- **Controller flags** as printed by `spillway --help`: names, defaults, and meaning.
- **Helm values** in `charts/spillway/values.yaml`: keys and defaults.
- **Replica markers**: the `spillway.kroy.io/managed-by` label and the `managed-by`, `source-from`, `profile-ref`, and `expires-at` annotations on replicas. Tooling may depend on them.
- **Metrics** listed under [Metrics](operations.md#metrics): names and label sets.

Not covered by the promise:

- Log line format and field names.
- Kubernetes Event reasons and messages.
- The internal Go packages (`internal/`, `cmd/`). `api/v1` is importable and covered.
- Exact reconcile timing, requeue intervals, and ordering across namespaces.
- The Kustomize manifests under `config/`, which track the chart but are a convenience for development.

## Versioning

- Version tags: `vMAJOR.MINOR.PATCH`
- Pre-releases: `vMAJOR.MINOR.PATCH-rc.N`
- Release tags trigger GitHub Actions automation for binaries, container image, Helm OCI chart, and GitHub release assets.
- `charts/spillway/Chart.yaml` `version` and `appVersion` match the release version (without leading `v`).

See [Releasing](releasing.md) for the maintainer process.

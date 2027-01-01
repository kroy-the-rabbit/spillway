# SpillwayProfile

Use a `SpillwayProfile` to replicate a set of Secrets and ConfigMaps without annotating the sources. The profile is a namespaced CRD; it lives in the namespace that owns the sources and lists what to replicate and where.

## API

- Group/version: `spillway.kroy.io/v1` (storage version). `v1alpha1` is still served, marked deprecated, and is removed no earlier than 1.2. The schemas are identical.
- Kind: `SpillwayProfile`, short name `swp`.
- Scope: namespaced. Sources must be in the profile's own namespace.

Install the CRD with the Helm chart (`installCRDs: true`, the default) or apply `config/crd` yourself.

## Example

```yaml
apiVersion: spillway.kroy.io/v1
kind: SpillwayProfile
metadata:
  name: platform-secrets
  namespace: platform
spec:
  # Target by name/glob, label selector, or both (union).
  targetNamespaces:
    - "team-*"
  targetSelector:
    matchLabels:
      env: prod
  excludeNamespaces:
    - team-dev
  sources:
    - kind: Secret
      name: shared-api-token
      includeKeys: ["token"]          # optional whitelist
    - kind: ConfigMap
      name: app-config
      excludeKeys: ["internal-notes"] # optional blacklist
```

## Spec

| Field | Type | Description |
|-------|------|-------------|
| `targetNamespaces` | `[]string` | Namespace names or globs, same syntax as `replicate-to`. Union with `targetSelector`. |
| `targetSelector` | `LabelSelector` | Select target namespaces by label. `matchExpressions` operators must be `In`, `NotIn`, `Exists`, or `DoesNotExist`. |
| `excludeNamespaces` | `[]string` | Names or globs never targeted. Exclusions always win. An entry that is not a name or `*` pattern pauses the profile. |
| `sources` | `[]ProfileSource` | Required, at least one entry. Each source is replicated independently. |
| `sources[].kind` | `Secret` or `ConfigMap` | Kind of the source object. |
| `sources[].name` | `string` | Name of the source in the profile's namespace. Required. |
| `sources[].includeKeys` | `[]string` | Whitelist of data keys. Mutually exclusive with `excludeKeys`. |
| `sources[].excludeKeys` | `[]string` | Blacklist of data keys. |

Validation is enforced by the CRD schema and CEL rules, so an invalid profile is rejected at admission. Key projection follows the same rules as the annotations, including the `Opaque` coercion for partially projected typed Secrets (see [Key projection](annotations.md#key-projection)).

## Reconciler behavior

The profile reconciler:

- Watches each referenced Secret and ConfigMap for creation, changes, and deletion, even with `--self-heal-interval=0`.
- Skips managed replicas as sources. A missing source triggers cleanup of its replicas. A temporary read or write failure preserves replicas still in scope and schedules a retry.
- Removes replicas from namespaces that no longer match (or when the profile is deleted).
- Enforces namespace `accept-from` consent annotations per source object. Profile sources appear in `accept-from` as `Kind/profileNamespace/sourceName`.
- Refuses to overwrite pre-existing unmanaged objects or annotation-managed replicas.
- Reports `status.replicatedNamespaces`.

Profile replicas carry `spillway.kroy.io/profile-ref` and are independent of annotation-based cleanup. The two mechanisms never interfere with each other.

Wildcards and globs never match protected namespaces (default `kube-system`). Explicit names and label selectors reach them only if the namespace has an `accept-from` annotation that matches the source.

## Status

| Field | Description |
|-------|-------------|
| `status.replicatedNamespaces` | Namespaces with at least one successfully reconciled replica in the last pass. |
| `status.conditions[type=SourcesAvailable]` | `True` when every source is available, `False` for missing or already managed sources, and `Unknown` on a source read error. |
| `status.conditions[type=Ready]` | `True` when every source was copied to every consenting target. Otherwise `False`, with reason `SyncFailed`, `SourceMissing`, `TargetConflict` (an object not owned by the profile exists), `InvalidExclude` or `InvalidSelector`. Targets refused by consent are counted in the message. |

```bash
kubectl get swp -n platform
kubectl describe swp platform-secrets -n platform
```

Reconcile outcomes are also recorded as Events on the profile (`ReplicationSucceeded`, `ReplicationFailed`, `InvalidSelector`) and counted in `spillway_replication_outcomes_total{mode="profile"}`.

## Consent with profiles

Combine a wide profile with `accept-from` on tenant namespaces for a pull-based model: the platform team defines what can be replicated, and each tenant opts in.

```yaml
apiVersion: spillway.kroy.io/v1
kind: SpillwayProfile
metadata:
  name: platform-bundle
  namespace: platform
spec:
  targetNamespaces:
    - "*"
  excludeNamespaces:
    - kube-system
    - kube-public
    - spillway-system
  sources:
    - kind: Secret
      name: registry-pull-secret
    - kind: ConfigMap
      name: tls-bundle
---
apiVersion: v1
kind: Namespace
metadata:
  name: team-payments
  annotations:
    spillway.kroy.io/accept-from: "Secret/platform/registry-pull-secret"
```

## Examples

| File | Demonstrates |
|------|-------------|
| [`examples/profile-basic.yaml`](https://github.com/kroy-the-rabbit/spillway/blob/main/examples/profile-basic.yaml) | Basic `SpillwayProfile`; no source annotations required |
| [`examples/profile-advanced.yaml`](https://github.com/kroy-the-rabbit/spillway/blob/main/examples/profile-advanced.yaml) | Multi-profile per-source key projection |
| [`examples/profile-with-consent.yaml`](https://github.com/kroy-the-rabbit/spillway/blob/main/examples/profile-with-consent.yaml) | `SpillwayProfile` combined with namespace consent |

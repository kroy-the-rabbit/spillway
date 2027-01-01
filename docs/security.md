# Security

This page explains what the controller can read and write, how to limit who can trigger replication, and how to verify that a release came from this project's CI.

To report a vulnerability, use GitHub [Security Advisories](https://github.com/kroy-the-rabbit/spillway/security/advisories/new) rather than a public issue. See [`SECURITY.md`](https://github.com/kroy-the-rabbit/spillway/blob/main/SECURITY.md) for the response timeline and supported versions.

## Cluster-wide RBAC scope

Spillway requires a `ClusterRole` with cluster-wide read access to `Secrets`, `ConfigMaps`, `Namespaces`, and `SpillwayProfiles`, plus cluster-wide write access to replicated `Secrets` and `ConfigMaps`, `spillwayprofiles/status`, and `spillwayprofiles/finalizers`. Leader election uses a namespaced `Role` limited to its own `Lease`. The cluster-wide access is by design: the controller must be able to read source objects and write replicas in any namespace.

The controller watches Secrets across the cluster, including objects without replication annotations. Principals that can act as its service account have the same access: treat the account as cluster admin. Restrict who can impersonate the account or run workloads under it.

Recommendations:

- Review the ClusterRole before deploying.
- Follow least privilege for the controller's ServiceAccount.
- Restrict `spillway.kroy.io/replicate-to`, `spillway.kroy.io/replicate-to-matching`, and `SpillwayProfile` creation to trusted principals via admission policy (see below).

## Shared clusters

The defaults suit clusters where everyone who can create Secrets is trusted. Anyone who can create a Secret can otherwise place one in any unprotected namespace, with labels other controllers may act on. On a multi-tenant cluster:

1. Require consent and protect system namespaces:
   ```yaml
   controller:
     requireNamespaceConsent: true
     protectedNamespaces: "kube-system,kube-public,spillway-system,argocd,cert-manager"
   ```
2. Apply the [admission policy](#admission-policies).
3. Limit write access to `SpillwayProfile`.
4. Pin the image by digest and [verify it](#supply-chain).

## Authorization model

### Namespace consent

By default, any namespace can receive replicas from any source (allow-by-default). For environments that require explicit namespace opt-in, run the controller with `--require-namespace-consent`:

```bash
helm upgrade spillway oci://ghcr.io/kroy-the-rabbit/charts/spillway \
  --namespace spillway-system \
  --reuse-values \
  --set controller.requireNamespaceConsent=true
```

Namespaces must then set `spillway.kroy.io/accept-from` to receive replicas:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: tenant-b
  annotations:
    spillway.kroy.io/accept-from: "*/platform/*"
```

The value syntax is documented under [Namespace consent](annotations.md#namespace-consent).

### Protected namespaces

Wildcards and globs never match protected namespaces (default `kube-system`). Explicit names and label selectors reach them only if the namespace has an `accept-from` annotation that matches the source. Set `--protected-namespaces` to the full comma-separated list, including `kube-system` to retain the default. For example, the following Helm values protect three namespaces.

```yaml
controller:
  protectedNamespaces: "kube-system,kube-public,cert-manager"
```

### Force-adopt

The `force-adopt` annotation is disabled by default. Enable it only with `--allow-force-adopt` and after reviewing admission policies to limit who may set this annotation.

```yaml
controller:
  allowForceAdopt: true
```

### Annotation filtering

Spillway never copies annotations or labels with `kubectl.kubernetes.io/`, `helm.sh/`, `argocd.argoproj.io/`, and other controller-specific prefixes to replicas. The full default list and the override are in [Operations](operations.md#annotation-filtering).

## Admission policies

Anyone who can create or update a Secret or ConfigMap can trigger cross-namespace replication unless you restrict the annotations. [`restrict-replication.yaml`](https://github.com/kroy-the-rabbit/spillway/blob/main/examples/admission-policies/restrict-replication.yaml) does this with the `ValidatingAdmissionPolicy` API built into Kubernetes 1.30 and later.

1. Set the controller's ServiceAccount in `matchConditions` if your release is not `spillway` in `spillway-system`.
2. Apply the policy:
   ```bash
   kubectl apply -f examples/admission-policies/restrict-replication.yaml
   ```
3. Grant access per source namespace:
   ```bash
   kubectl create rolebinding spillway-source -n platform \
     --clusterrole=spillway-source --group=platform-team
   ```

Permissions are verbs on the virtual resource `replications.spillway.kroy.io`:

| Verb | Allows | `spillway-source` | `spillway-source-admin` |
|------|--------|-------------------|-------------------------|
| `create` | `replicate-to` with explicit names | Yes | Yes |
| `broadcast` | `all`, globs, `replicate-to-matching` | No | Yes |
| `adopt` | `force-adopt` | No | Yes |

The policy applies to every create or update of an annotated object, so users without `create` cannot edit an existing source either. GitOps controllers that manage sources need a binding too.

Control profiles with ordinary RBAC on `spillwayprofiles.spillway.kroy.io`. A profile can replicate any Secret in its namespace, even one its author cannot read, so grant write access only to users trusted with all of them.

## Network exposure

The metrics endpoint (`:8080`) exposes Prometheus counters with replication statistics. No secret data is exposed. The default Helm NetworkPolicy limits metrics ingress to pods in the release namespace; add explicit `networkPolicy.ingress` rules if your scraper runs elsewhere.

## Supply chain

Container images are published to `ghcr.io/kroy-the-rabbit/spillway` and the Helm chart to `oci://ghcr.io/kroy-the-rabbit/charts/spillway`. Every release is signed keylessly with [Sigstore cosign](https://github.com/sigstore/cosign) using the GitHub Actions OIDC identity of the release workflow, and ships SPDX SBOMs. Verification requires cosign v3.0 or newer (signatures use the Sigstore bundle format).

The signing identity for a release tag `vX.Y.Z` is `https://github.com/kroy-the-rabbit/spillway/.github/workflows/release.yaml@refs/tags/vX.Y.Z` issued by `https://token.actions.githubusercontent.com`.

In the commands below, replace `<version>` with the release version without the leading `v`.

Verify the container image:

```sh
cosign verify \
  --certificate-identity-regexp '^https://github.com/kroy-the-rabbit/spillway/.github/workflows/release.yaml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/kroy-the-rabbit/spillway:<version>
```

Verify the Helm chart:

```sh
cosign verify \
  --certificate-identity-regexp '^https://github.com/kroy-the-rabbit/spillway/.github/workflows/release.yaml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/kroy-the-rabbit/charts/spillway:<version>
```

Verify the binary checksums (`checksums.txt` and `checksums.txt.sigstore.json` are attached to the GitHub release), then check the tarballs against them:

```sh
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github.com/kroy-the-rabbit/spillway/.github/workflows/release.yaml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
sha256sum --check --ignore-missing checksums.txt
```

Verify the image SBOM attestations (one SPDX SBOM per platform is attested to the multi-arch image; the same SBOMs plus a source-tree SBOM are attached to the GitHub release as `spillway_<version>_*_sbom.spdx.json`):

```sh
cosign verify-attestation --type spdxjson \
  --certificate-identity-regexp '^https://github.com/kroy-the-rabbit/spillway/.github/workflows/release.yaml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/kroy-the-rabbit/spillway:<version>
```

To pin to exactly one release, replace `--certificate-identity-regexp` with `--certificate-identity https://github.com/kroy-the-rabbit/spillway/.github/workflows/release.yaml@refs/tags/v<version>`. Pin deployments to an image digest rather than `latest` in sensitive environments.

GitHub Actions workflows are pinned to commit SHAs to prevent silent supply chain updates.

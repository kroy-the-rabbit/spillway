#!/usr/bin/env bash
# Verify controller options survive Helm type coercion and use matching ports.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

render() {
  helm template spillway charts/spillway -n spillway-system "$@"
}

custom="$(render --set controller.selfHealInterval=0 \
  --set controller.metricsBindAddress=:7070 \
  --set-string 'controller.healthProbeBindAddress=[::]:7071' \
  --set metrics.serviceMonitor.enabled=true \
  --set podDisruptionBudget.maxUnavailable=0)"
for expected in '--self-heal-interval=0' 'containerPort: 7070' 'containerPort: 7071' \
    '- port: metrics' '- port: probes' 'targetPort: metrics' 'kind: ServiceMonitor' 'maxUnavailable: 0'; do
  command grep -Fq -- "$expected" <<< "$custom" || { echo "Missing $expected"; exit 1; }
done

disabled="$(render --set controller.metricsBindAddress=0 --set metrics.serviceMonitor.enabled=true)"
if command grep -Eq '^(kind: (Service|ServiceMonitor)$| +(- port: metrics|- name: metrics)$)' <<< "$disabled"; then
  echo "Metrics resources rendered with the listener disabled"
  exit 1
fi
no_probes="$(render --set controller.healthProbeBindAddress=0)"
if command grep -Eq ' (livenessProbe:|readinessProbe:|startupProbe:|- name: probes|- port: probes)$' <<< "$no_probes"; then
  echo "Probe resources rendered with the listener disabled"
  exit 1
fi
if render --set controller.healthProbeBindAddress=:99999 >/dev/null 2>&1; then
  echo "Invalid probe port accepted"
  exit 1
fi
if render | awk '/^kind: ClusterRole$/{c=1} /^---/{c=0} c' | command grep -q leases; then
  echo "Lease access must stay in the release namespace"
  exit 1
fi
render | command grep -q '^kind: RoleBinding$' || { echo "Leader election RoleBinding missing"; exit 1; }
echo "Helm value checks passed"

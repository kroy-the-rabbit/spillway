#!/usr/bin/env bash
# Exercise migration error handling without contacting a cluster.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export PATH="$work:$PATH" calls="$work/calls" STORAGE_VERSION=v1

cat > "$work/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> "$calls"
case "$*" in
  "get crd "*resourceVersion*)
    [[ "$scenario" != crd-error ]] || exit 1
    [[ "$scenario" != absent ]] || exit 0
    echo '123|v1|["v1alpha1","v1"]' ;;
  "get crd "*storedVersions*) echo '["v1"]' ;;
  "get spillwayprofiles."*" --all-namespaces "*)
    echo "platform/first"
    [[ "$scenario" != list-error ]] || exit 1
    echo "platform/second" ;;
  "get spillwayprofiles."*)
    [[ "$scenario" != read-error ]] || exit 1
    [[ "$scenario" != deleted ]] || exit 0
    echo '{"kind":"SpillwayProfile"}' ;;
  "replace -f -")
    [[ "$(cat)" == '{"kind":"SpillwayProfile"}' && "$scenario" != write-error ]] ;;
  "patch crd "*)
    [[ "$*" == *'{"metadata":{"resourceVersion":"123"},"status":{"storedVersions":["v1"]}}'* ]] ;;
  *) echo "unexpected command: $*" >&2; exit 2 ;;
esac
STUB
chmod +x "$work/kubectl"

for scenario in crd-error list-error read-error write-error absent deleted dry-run success; do
  export scenario
  : > "$calls"
  args=()
  if [[ "$scenario" == dry-run ]]; then args+=(--dry-run); fi
  result=0
  ./migrate-storage-version.sh "${args[@]}" > "$work/output" 2>&1 || result=$?
  writes="$(command grep -c '^replace ' "$calls" || true)"
  patches="$(command grep -c '^patch ' "$calls" || true)"
  case "$scenario" in
    *-error) (( result != 0 && patches == 0 )) ;;
    absent|dry-run) (( result == 0 && patches == 0 && writes == 0 )) ;;
    deleted) (( result == 0 && patches == 1 && writes == 0 )) ;;
    success) (( result == 0 && patches == 1 && writes == 2 )) ;;
  esac || { echo "FAIL: $scenario"; cat "$work/output" "$calls"; exit 1; }
  echo "PASS: $scenario"
done

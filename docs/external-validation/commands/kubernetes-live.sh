#!/usr/bin/env bash
set -Eeuo pipefail
: "${K8S_ENDPOINT:?set K8S_ENDPOINT}"
: "${K8S_SECRET:?set K8S_SECRET}"
: "${VALIDATION_EVIDENCE_DIR:?set VALIDATION_EVIDENCE_DIR}"
mkdir -p "$VALIDATION_EVIDENCE_DIR/results"
KUBECTL=(kubectl)
if [[ -n "${KUBE_CONTEXT:-}" ]]; then KUBECTL+=(--context "$KUBE_CONTEXT"); fi
"${KUBECTL[@]}" get nodes -o json >"$VALIDATION_EVIDENCE_DIR/results/nodes.json"
helm lint deploy/cairn-agent >"$VALIDATION_EVIDENCE_DIR/results/helm-lint.txt"
for arch in amd64 arm64; do
  helm template cairn-agent-$arch deploy/cairn-agent \
    --set-string endpoint="$K8S_ENDPOINT" \
    --set-string existingSecret="$K8S_SECRET" \
    --set-string secretKey="${K8S_SECRET_KEY:-token}" \
    --set-string nodeSelector.kubernetes.io/arch="$arch" \
    >"$VALIDATION_EVIDENCE_DIR/results/helm-$arch.yaml"
done
KUBE_CONTEXT="${KUBE_CONTEXT:-}" K8S_NAMESPACE="$K8S_NAMESPACE" K8S_ENDPOINT="$K8S_ENDPOINT" \
  K8S_SECRET="$K8S_SECRET" K8S_SECRET_KEY="${K8S_SECRET_KEY:-token}" \
  make k8s-live >"$VALIDATION_EVIDENCE_DIR/results/k8s-live.txt"
echo "Next: pause the Cairn receiver, confirm Vector disk queue growth, restore the receiver, and record unique IDs before and after queue drain."

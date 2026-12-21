#!/usr/bin/env bash
set -Eeuo pipefail

# Cluster e2e smoke test for the unifi-port-forward branch.
#
# The test:
#   1. Builds the current working tree into a local linux/amd64 image and
#      pushes it to the registry (unless SMOKE_SKIP_BUILD/SMOKE_SKIP_PUSH are set).
#   2. If Argo CD is present, temporarily pauses auto-sync for the controller
#      Application and its app-of-apps parents so live patches are not reverted.
#   3. Applies the branch CRDs/RBAC and rolls the controller to the local image.
#   4. Exercises annotated Services, PortForwardRule conflict/range/gatewayRef,
#      NATPolicyRule gatewayRef, and (optionally) annotated Gateway lifecycle.
#   5. Cleans up all smoke resources and restores the original image, CRDs/RBAC,
#      and Argo CD sync policies.
#
# Requirements: kubectl, jq, docker, curl (only for SMOKE_PROBE_URL).
# Run from anywhere with KUBECONFIG pointing at the target cluster.
#
# Environment (all optional except registry credentials when pushing):
#   SMOKE_EXPECTED_CONTEXT          require this kube context if set
#   SMOKE_NAMESPACE                 smoke namespace (default: upf-smoke)
#   SMOKE_PORT_BASE                 unused high port block start (default: 39480)
#   SMOKE_IMAGE_REPO                image repo (default: repo's GHCR path)
#   SMOKE_IMAGE_TAG, SMOKE_IMAGE    override tag or full image reference
#   SMOKE_SKIP_BUILD, SMOKE_SKIP_PUSH   set to 1 to reuse an existing image
#   SMOKE_ARGOCD_APPS               comma/space-separated Argo CD Applications
#                                   to pause (default: auto-detect controller
#                                   Application and its app-of-apps parents)
#   ARGOCD_NAMESPACE                Argo CD namespace (default: argocd)
#   SMOKE_SKIP_ARGOCD=1             skip Argo CD pause/restore
#   SMOKE_GATEWAY_NAMESPACE, SMOKE_GATEWAY_NAME
#                                   Gateway used for gatewayRef tests (default:
#                                   auto-detect a ready IPv4 Gateway with a TCP
#                                   listener; gatewayClassName is derived from it)
#   SMOKE_WAN_INTERFACE             WAN interface name (default: auto-detect
#                                   from existing NATPolicyRules, else "Internet 1")
#   SMOKE_SKIP_GATEWAY_ANNOTATION=1 skip dedicated annotated Gateway lifecycle
#   SMOKE_PROBE_URL                 optional URL to curl after Service creation

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

NS="${SMOKE_NAMESPACE:-upf-smoke}"
PORT_BASE="${SMOKE_PORT_BASE:-39480}"
CONTROLLER_NS="${CONTROLLER_NAMESPACE:-unifi-port-forward}"
CONTROLLER_DEPLOY="${CONTROLLER_DEPLOYMENT:-unifi-port-forward}"
ARGO_NS="${ARGOCD_NAMESPACE:-argocd}"
ARGOCD_APPS="${SMOKE_ARGOCD_APPS:-}"
SKIP_ARGOCD="${SMOKE_SKIP_ARGOCD:-0}"
EXPECTED_CONTEXT="${SMOKE_EXPECTED_CONTEXT:-}"
IMAGE_REPO="${SMOKE_IMAGE_REPO:-ghcr.io/fiskhest/unifi-port-forward}"
IMAGE_TAG="${SMOKE_IMAGE_TAG:-smoke-$(git rev-parse --short=12 HEAD)}"
IMAGE="${SMOKE_IMAGE:-${IMAGE_REPO}:${IMAGE_TAG}}"
SKIP_BUILD="${SMOKE_SKIP_BUILD:-0}"
SKIP_PUSH="${SMOKE_SKIP_PUSH:-0}"
SKIP_GATEWAY_ANNOTATION="${SMOKE_SKIP_GATEWAY_ANNOTATION:-0}"
PROBE_URL="${SMOKE_PROBE_URL:-}"
TIMEOUT="${SMOKE_TIMEOUT:-120}"
ROLLOUT_TIMEOUT="${SMOKE_ROLLOUT_TIMEOUT:-180}"
GATEWAY_TIMEOUT="${SMOKE_GATEWAY_TIMEOUT:-180}"
GATEWAY_REF_NS="${SMOKE_GATEWAY_NAMESPACE:-}"
GATEWAY_REF_NAME="${SMOKE_GATEWAY_NAME:-}"
GATEWAY_CLASS=""
GATEWAY_REF_PORT=""
WAN_INTERFACE="${SMOKE_WAN_INTERFACE:-}"
PFR_RESOURCE="portforwardrules.unifi-port-forward.fiskhe.st"
NAT_RESOURCE="natpolicyrules.unifi-port-forward.fiskhe.st"

PORT_SVC="$PORT_BASE"
RANGE_START=$((PORT_BASE + 1))
RANGE_END=$((PORT_BASE + 3))
PORT_GW_PFR=$((PORT_BASE + 4))
PORT_NAT=$((PORT_BASE + 5))
PORT_GW_ANN=$((PORT_BASE + 6))
PORT_DISABLED=$((PORT_BASE + 7))

if (( PORT_BASE < 1024 || PORT_BASE > 65000 )); then
  echo "ERROR: SMOKE_PORT_BASE must be between 1024 and 65000" >&2
  exit 1
fi

step() { printf '\n==> %s\n' "$*"; }
info() { printf '    %s\n' "$*"; }
warn() { printf 'WARN: %s\n' "$*" >&2; }
fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/upf-smoke.XXXXXX")"
ORIG_DEPLOY_IMAGE=""
ORIG_CONTAINER=""
ORIG_REPLICAS=""
ARGO_APPS=()
ARGO_TOUCHED=0
BASELINE_TAKEN=0
BASELINE_NAT=""
BASELINE_PFR=""

cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  set +e

  if (( rc != 0 )); then
    echo
    echo "Smoke test failed; collecting diagnostics..." >&2
    if kubectl get namespace "$NS" >/dev/null 2>&1; then
      echo "--- smoke namespace resources ---" >&2
      kubectl -n "$NS" get all,portforwardrules,natpolicyrules,gateways -o wide 2>/dev/null | sed 's/^/  /' >&2
      echo "--- recent smoke namespace events ---" >&2
      kubectl -n "$NS" get events --sort-by=.lastTimestamp 2>/dev/null | tail -40 | sed 's/^/  /' >&2
    fi
    echo "--- recent controller logs ---" >&2
    kubectl -n "$CONTROLLER_NS" logs "deployment/$CONTROLLER_DEPLOY" --tail=100 2>/dev/null | sed 's/^/  /' >&2
  fi

  if kubectl get namespace "$NS" >/dev/null 2>&1; then
    echo
    echo "Cleaning up namespace $NS ..."
    kubectl delete namespace "$NS" --ignore-not-found --wait=true --timeout="${TIMEOUT}s" >/dev/null 2>&1
    if kubectl get namespace "$NS" >/dev/null 2>&1; then
      warn "namespace $NS still exists after cleanup timeout"
    fi
  fi

  if (( BASELINE_TAKEN == 1 && rc == 0 )); then
    if ! compare_baseline; then
      rc=1
    fi
  fi

  if [[ -n "$ORIG_DEPLOY_IMAGE" ]]; then
    echo
    echo "Restoring original controller image and replica count ..."
    local current_image current_replicas
    current_image="$(kubectl -n "$CONTROLLER_NS" get deployment "$CONTROLLER_DEPLOY" -o jsonpath="{.spec.template.spec.containers[?(@.name==\"$ORIG_CONTAINER\")].image}" 2>/dev/null)"
    current_replicas="$(kubectl -n "$CONTROLLER_NS" get deployment "$CONTROLLER_DEPLOY" -o jsonpath='{.spec.replicas}' 2>/dev/null)"
    if [[ "$current_image" != "$ORIG_DEPLOY_IMAGE" || "$current_replicas" != "$ORIG_REPLICAS" ]]; then
      kubectl -n "$CONTROLLER_NS" scale "deployment/$CONTROLLER_DEPLOY" --replicas=0 >/dev/null 2>&1
      kubectl -n "$CONTROLLER_NS" set image "deployment/$CONTROLLER_DEPLOY" "$ORIG_CONTAINER=$ORIG_DEPLOY_IMAGE" >/dev/null 2>&1
      kubectl -n "$CONTROLLER_NS" scale "deployment/$CONTROLLER_DEPLOY" --replicas="$ORIG_REPLICAS" >/dev/null 2>&1
      kubectl -n "$CONTROLLER_NS" rollout status "deployment/$CONTROLLER_DEPLOY" --timeout="${ROLLOUT_TIMEOUT}s" >/dev/null 2>&1 \
        || warn "controller rollout back to original image did not complete in time"
    fi
  fi

  if [[ -d "$TMP_DIR/originals" ]]; then
    echo "Restoring original CRD/RBAC objects ..."
    for restore_file in "$TMP_DIR"/originals/*.json; do
      [[ -e "$restore_file" ]] || continue
      kubectl apply --server-side --force-conflicts -f "$restore_file" >/dev/null 2>&1 \
        || warn "failed to restore $(basename "$restore_file")"
    done
  fi

  if (( ARGO_TOUCHED == 1 )); then
    echo "Restoring Argo CD sync policies ..."
    if ! restore_argocd; then
      warn "failed to restore one or more Argo CD sync policies"
    fi
  fi

  rm -rf "$TMP_DIR"
  exit "$rc"
}

on_signal() {
  exit "$1"
}

trap cleanup EXIT
trap 'on_signal 130' INT
trap 'on_signal 143' TERM

wait_until() {
  local description="$1"
  local timeout="$2"
  shift 2
  local deadline=$((SECONDS + timeout))
  while (( SECONDS < deadline )); do
    if "$@"; then
      return 0
    fi
    sleep 2
  done
  fail "timed out after ${timeout}s waiting for ${description}"
}

resource_exists() {
  local kind="$1" name="$2"
  kubectl -n "$NS" get "$kind" "$name" >/dev/null 2>&1
}

resource_gone() {
  local kind="$1" name="$2"
  ! resource_exists "$kind" "$name"
}

namespace_gone() {
  ! kubectl get namespace "$NS" >/dev/null 2>&1
}

has_event() {
  local kind="$1" name="$2" reason="$3" needle="${4:-}"
  kubectl -n "$NS" get events \
    --field-selector "involvedObject.kind=${kind},involvedObject.name=${name},reason=${reason}" \
    -o json 2>/dev/null \
  | jq -e --arg needle "$needle" '
      any(.items[]?;
        ($needle == "") or ((.message // "") | contains($needle))
      )' >/dev/null 2>&1
}

service_has_ip() {
  local ip
  ip="$(kubectl -n "$NS" get service "$1" -o jsonpath='{.status.loadBalancer.ingress[0].ip}' 2>/dev/null || true)"
  [[ -n "$ip" ]]
}

pfr_phase_is() {
  local name="$1" phase="$2"
  [[ "$(kubectl -n "$NS" get portforwardrule "$name" -o jsonpath='{.status.phase}' 2>/dev/null || true)" == "$phase" ]]
}

pfr_has_conflicts() {
  kubectl -n "$NS" get portforwardrule "$1" -o json 2>/dev/null \
    | jq -e '(.status.phase == "Failed") and ((.status.conflicts // []) | length > 0)' >/dev/null 2>&1
}

nat_phase_is() {
  local name="$1" phase="$2"
  [[ "$(kubectl -n "$NS" get natpolicyrule "$name" -o jsonpath='{.status.phase}' 2>/dev/null || true)" == "$phase" ]]
}

gateway_has_address() {
  kubectl -n "$NS" get gateway smoke-gw -o json 2>/dev/null \
    | jq -e '(.status.addresses // []) | any(.type == "IPAddress" and ((.value // "") | length > 0))' >/dev/null 2>&1
}

gateway_has_controller_finalizer() {
  local finalizers
  finalizers="$(kubectl -n "$NS" get gateway smoke-gw -o jsonpath='{.metadata.finalizers}' 2>/dev/null || true)"
  grep -q 'unifi-port-forward.fiskhe.st/gateway-protection' <<<"$finalizers"
}

gateway_lacks_controller_finalizer() {
  ! gateway_has_controller_finalizer
}

controller_pods_gone() {
  local count
  count="$(kubectl -n "$CONTROLLER_NS" get pods -l "app=$CONTROLLER_DEPLOY" --no-headers 2>/dev/null | wc -l)"
  [[ "$count" -eq 0 ]]
}

controller_initialized() {
  local logs
  logs="$(kubectl -n "$CONTROLLER_NS" logs "deployment/$CONTROLLER_DEPLOY" --tail=250 2>/dev/null || true)"
  grep -q 'Initial reconciliation sync completed' <<<"$logs"
}

save_resource() {
  local out="$1"
  shift
  kubectl get "$@" -o json \
    | jq 'del(.metadata.resourceVersion, .metadata.generation, .metadata.managedFields, .metadata.creationTimestamp, .metadata.uid, .status)' \
    > "$out"
}

resolve_argo_apps() {
  ARGO_APPS=()
  if [[ "$SKIP_ARGOCD" == "1" ]]; then
    info "Skipping Argo CD pause (SMOKE_SKIP_ARGOCD=1)"
    return 0
  fi
  if [[ -n "$ARGOCD_APPS" ]]; then
    read -r -a ARGO_APPS <<<"${ARGOCD_APPS//,/ }"
    local app
    for app in "${ARGO_APPS[@]}"; do
      kubectl -n "$ARGO_NS" get application "$app" >/dev/null 2>&1 \
        || fail "Argo CD Application $ARGO_NS/$app not found"
    done
    return 0
  fi
  if ! kubectl get crd applications.argoproj.io >/dev/null 2>&1; then
    info "Argo CD Applications CRD not found; skipping Argo CD pause"
    return 0
  fi
  local app="$CONTROLLER_DEPLOY" owner visited=" "
  if ! kubectl -n "$ARGO_NS" get application "$app" >/dev/null 2>&1; then
    info "Argo CD Application $ARGO_NS/$app not found; skipping Argo CD pause"
    return 0
  fi
  while [[ -n "$app" ]]; do
    if [[ "$visited" == *" $app "* ]]; then
      break
    fi
    if ! kubectl -n "$ARGO_NS" get application "$app" >/dev/null 2>&1; then
      break
    fi
    ARGO_APPS+=("$app")
    visited="${visited}${app} "
    owner="$(kubectl -n "$ARGO_NS" get application "$app" -o json 2>/dev/null \
      | jq -r '.metadata.annotations["argocd.argoproj.io/tracking-id"] // empty | split(":")[0] // empty')"
    app="$owner"
  done
  if (( ${#ARGO_APPS[@]} > 0 )); then
    info "Argo CD Applications to pause: ${ARGO_APPS[*]}"
  fi
}

save_argo_policies() {
  if (( ${#ARGO_APPS[@]} == 0 )); then
    return 0
  fi
  mkdir -p "$TMP_DIR/argo"
  local app
  for app in "${ARGO_APPS[@]}"; do
    kubectl -n "$ARGO_NS" get application "$app" -o json \
      | jq '.spec.syncPolicy.automated // null' \
      > "$TMP_DIR/argo/$app.automated.json"
  done
}

set_argo_automated() {
  local app="$1" automated="$2" payload
  payload="$(jq -cn --argjson automated "$automated" \
    '{spec:{syncPolicy:{automated:$automated}}}')"
  kubectl -n "$ARGO_NS" patch application "$app" --type=merge -p "$payload" >/dev/null
}

pause_argocd() {
  if (( ${#ARGO_APPS[@]} == 0 )); then
    return 0
  fi
  save_argo_policies
  ARGO_TOUCHED=1
  local app all_paused
  for _ in 1 2 3 4 5; do
    for app in "${ARGO_APPS[@]}"; do
      set_argo_automated "$app" null
    done
    sleep 1
    all_paused=1
    for app in "${ARGO_APPS[@]}"; do
      if [[ "$(kubectl -n "$ARGO_NS" get application "$app" -o json | jq -c '.spec.syncPolicy.automated // null')" != "null" ]]; then
        all_paused=0
      fi
    done
    if (( all_paused == 1 )); then
      return 0
    fi
  done
  return 1
}

restore_argocd() {
  if (( ${#ARGO_APPS[@]} == 0 )); then
    ARGO_TOUCHED=0
    return 0
  fi
  local failed=0 app saved
  for app in "${ARGO_APPS[@]}"; do
    saved="$TMP_DIR/argo/$app.automated.json"
    [[ -f "$saved" ]] || continue
    if ! set_argo_automated "$app" "$(cat "$saved")"; then
      failed=1
    fi
  done
  ARGO_TOUCHED=0
  return "$failed"
}

snapshot_nat() {
  kubectl get "$NAT_RESOURCE" -A -o json 2>/dev/null | jq -c '
    [.items[] | {
      namespace: .metadata.namespace,
      name: .metadata.name,
      uid: .metadata.uid,
      generation: .metadata.generation,
      phase: .status.phase,
      routerRuleID: .status.routerRuleID,
      destinationIP: .status.resolvedDestinationIP,
      destinationPort: .status.resolvedDestinationPort,
      protocol: .status.resolvedProtocol,
      spec: .spec
    }] | sort_by(.namespace, .name)'
}

snapshot_pfr() {
  kubectl get "$PFR_RESOURCE" -A -o json 2>/dev/null | jq -c '
    [.items[] | {
      namespace: .metadata.namespace,
      name: .metadata.name,
      uid: .metadata.uid,
      generation: .metadata.generation,
      phase: .status.phase,
      routerRuleID: .status.routerRuleID,
      externalPorts: .status.externalPorts,
      serviceStatus: .status.serviceStatus,
      gatewayStatus: .status.gatewayStatus,
      spec: .spec
    }] | sort_by(.namespace, .name)'
}

settle_baseline() {
  local prev_nat="" prev_pfr="" cur_nat cur_pfr deadline=$((SECONDS + 30))
  while (( SECONDS < deadline )); do
    cur_nat="$(snapshot_nat)" || return 1
    cur_pfr="$(snapshot_pfr)" || return 1
    if [[ "$cur_nat" == "$prev_nat" && "$cur_pfr" == "$prev_pfr" ]]; then
      BASELINE_NAT="$cur_nat"
      BASELINE_PFR="$cur_pfr"
      return 0
    fi
    prev_nat="$cur_nat"
    prev_pfr="$cur_pfr"
    sleep 2
  done
  BASELINE_NAT="$prev_nat"
  BASELINE_PFR="$prev_pfr"
  return 0
}

compare_baseline() {
  local current_nat current_pfr failed=0
  current_nat="$(snapshot_nat)" || return 1
  current_pfr="$(snapshot_pfr)" || return 1
  if [[ "$current_nat" != "$BASELINE_NAT" ]]; then
    echo "ERROR: existing NATPolicyRules changed during smoke test:" >&2
    diff -u <(jq . <<<"$BASELINE_NAT") <(jq . <<<"$current_nat") >&2 || true
    failed=1
  fi
  if [[ "$current_pfr" != "$BASELINE_PFR" ]]; then
    echo "ERROR: existing PortForwardRules changed during smoke test:" >&2
    diff -u <(jq . <<<"$BASELINE_PFR") <(jq . <<<"$current_pfr") >&2 || true
    failed=1
  fi
  return "$failed"
}

extract_deployment_clusterrole() {
  awk 'BEGIN { RS="---" } {
    n = split($0, lines, "\n")
    for (i = 1; i <= n; i++) {
      if (lines[i] == "kind: ClusterRole") {
        print "---"
        print $0
        next
      }
    }
  }' manifests/deployment.yaml
}

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || fail "required command not found: $1"
}

# ---------------------------------------------------------------------------
# Preflight
# ---------------------------------------------------------------------------
for cmd in kubectl jq docker; do
  require_cmd "$cmd"
done
if [[ -n "$PROBE_URL" ]]; then
  require_cmd curl
fi

step "Preflight"
CURRENT_CONTEXT="$(kubectl config current-context 2>/dev/null || true)"
info "kube context: ${CURRENT_CONTEXT:-<unknown>}"
if [[ -n "$EXPECTED_CONTEXT" && "$CURRENT_CONTEXT" != "$EXPECTED_CONTEXT" ]]; then
  fail "expected kube context '$EXPECTED_CONTEXT', got '$CURRENT_CONTEXT' (set SMOKE_EXPECTED_CONTEXT to override)"
fi
kubectl get namespace "$CONTROLLER_NS" >/dev/null || fail "namespace $CONTROLLER_NS not found"
kubectl -n "$CONTROLLER_NS" get deployment "$CONTROLLER_DEPLOY" >/dev/null || fail "deployment $CONTROLLER_NS/$CONTROLLER_DEPLOY not found"
[[ -d manifests/crd && -d manifests/rbac ]] || fail "run this script from the repository (manifest directories missing)"

if [[ -z "$GATEWAY_REF_NS" && -z "$GATEWAY_REF_NAME" ]]; then
  # Prefer a Gateway with an HTTP/TCP listener on port 80, otherwise any ready
  # Gateway with an IPv4 status address and a TCP-capable listener.
  GATEWAY_CANDIDATE="$(kubectl get gateways.gateway.networking.k8s.io -A -o json 2>/dev/null | jq -r '
    [ .items[]
      | select(([.status.addresses[]?
                  | select(.type == "IPAddress")
                  | .value // ""
                  | select(length > 0)] | length) > 0)
      | select(any(.spec.listeners[]?;
          ((.port // 0) > 0) and
          (((.protocol // "") | ascii_upcase) as $p
           | ($p == "HTTP" or $p == "HTTPS" or $p == "TLS" or $p == "TCP"))))
      | {
          ns: .metadata.namespace,
          name: .metadata.name,
          pref: (if any(.spec.listeners[]?;
                     ((.port // 0) == 80) and
                     (((.protocol // "") | ascii_upcase) as $p
                      | ($p == "HTTP" or $p == "HTTPS" or $p == "TLS" or $p == "TCP")))
                   then 0 else 1 end)
        }
    ] | sort_by(.pref, .ns, .name) | .[0]
    | if . == null then empty else "\(.ns)\t\(.name)" end' 2>/dev/null || true)"
  if [[ -n "$GATEWAY_CANDIDATE" ]]; then
    IFS=$'\t' read -r GATEWAY_REF_NS GATEWAY_REF_NAME <<<"$GATEWAY_CANDIDATE"
  fi
fi
if [[ -z "$GATEWAY_REF_NS" || -z "$GATEWAY_REF_NAME" ]]; then
  fail "no suitable Gateway found; set SMOKE_GATEWAY_NAMESPACE and SMOKE_GATEWAY_NAME"
fi
GATEWAY_JSON="$(kubectl -n "$GATEWAY_REF_NS" get gateway "$GATEWAY_REF_NAME" -o json 2>/dev/null)" \
  || fail "gateway $GATEWAY_REF_NS/$GATEWAY_REF_NAME not found"
GW_REF_ADDR="$(jq -r '[.status.addresses[]? | select(.type == "IPAddress") | .value // "" | select(length > 0)][0] // empty' <<<"$GATEWAY_JSON")"
[[ -n "$GW_REF_ADDR" ]] || fail "gateway $GATEWAY_REF_NS/$GATEWAY_REF_NAME has no IPAddress status"
GATEWAY_CLASS="$(jq -r '.spec.gatewayClassName // empty' <<<"$GATEWAY_JSON")"
[[ -n "$GATEWAY_CLASS" ]] || fail "gateway $GATEWAY_REF_NS/$GATEWAY_REF_NAME has no gatewayClassName"
GATEWAY_REF_PORT="$(jq -r '
  [.spec.listeners[]?
   | select((.port // 0) > 0)
   | select(((.protocol // "") | ascii_upcase) as $p
            | ($p == "HTTP" or $p == "HTTPS" or $p == "TLS" or $p == "TCP"))
   | .port]
  | if index(80) != null then 80 else (.[0] // empty) end' <<<"$GATEWAY_JSON")"
[[ -n "$GATEWAY_REF_PORT" ]] || fail "gateway $GATEWAY_REF_NS/$GATEWAY_REF_NAME has no TCP-capable listener"

if [[ -z "$WAN_INTERFACE" ]]; then
  WAN_INTERFACE="$(kubectl get "$NAT_RESOURCE" -A -o json 2>/dev/null \
    | jq -r '[.items[] | .spec.wanInterface // empty | select(length > 0)][0] // empty' || true)"
  if [[ -z "$WAN_INTERFACE" ]]; then
    WAN_INTERFACE="Internet 1"
  fi
fi

info "gatewayRef target: $GATEWAY_REF_NS/$GATEWAY_REF_NAME -> $GW_REF_ADDR:$GATEWAY_REF_PORT (class $GATEWAY_CLASS)"
info "WAN interface: $WAN_INTERFACE"
info "smoke ports: $PORT_SVC, ${RANGE_START}-${RANGE_END}, $PORT_GW_PFR, $PORT_NAT, $PORT_GW_ANN, $PORT_DISABLED"
info "image: $IMAGE"

# ---------------------------------------------------------------------------
# Build and push image
# ---------------------------------------------------------------------------
if [[ "$SKIP_BUILD" != "1" ]]; then
  step "Building local docker image"
  docker build --platform linux/amd64 -t "$IMAGE" .
else
  step "Skipping local docker build (SMOKE_SKIP_BUILD=1)"
fi

if [[ "$SKIP_PUSH" != "1" ]]; then
  step "Pushing image to registry"
  docker push "$IMAGE"
else
  step "Skipping image push (SMOKE_SKIP_PUSH=1)"
fi

# ---------------------------------------------------------------------------
# Save live state and pause Argo CD auto-sync
# ---------------------------------------------------------------------------
step "Saving live state and pausing Argo CD sync"
mkdir -p "$TMP_DIR/originals"
DEPLOY_JSON="$(kubectl -n "$CONTROLLER_NS" get deployment "$CONTROLLER_DEPLOY" -o json)"
ORIG_CONTAINER="$(jq -r '.spec.template.spec.containers[0].name' <<<"$DEPLOY_JSON")"
ORIG_DEPLOY_IMAGE="$(jq -r --arg name "$ORIG_CONTAINER" '.spec.template.spec.containers[] | select(.name == $name) | .image' <<<"$DEPLOY_JSON")"
ORIG_REPLICAS="$(jq -r '.spec.replicas // 1' <<<"$DEPLOY_JSON")"
[[ -n "$ORIG_CONTAINER" && -n "$ORIG_DEPLOY_IMAGE" ]] || fail "could not determine current controller image"
info "original controller image: $ORIG_DEPLOY_IMAGE (replicas: $ORIG_REPLICAS)"

save_resource "$TMP_DIR/originals/crd-portforwardrules.json" crd portforwardrules.unifi-port-forward.fiskhe.st
save_resource "$TMP_DIR/originals/crd-natpolicyrules.json" crd natpolicyrules.unifi-port-forward.fiskhe.st
save_resource "$TMP_DIR/originals/clusterrole-unifi-port-forward.json" clusterrole unifi-port-forward
save_resource "$TMP_DIR/originals/clusterrole-portforwardrule-controller.json" clusterrole portforwardrule-controller

resolve_argo_apps
if (( ${#ARGO_APPS[@]} > 0 )); then
  pause_argocd || fail "could not pause Argo CD auto-sync for ${ARGO_APPS[*]}"
  info "Argo CD auto-sync paused"
else
  info "No Argo CD auto-sync to pause"
fi

# ---------------------------------------------------------------------------
# Apply branch manifests and deploy the local image
# ---------------------------------------------------------------------------
step "Applying branch CRDs and RBAC"
kubectl apply --server-side --force-conflicts -f manifests/crd/ >/dev/null
kubectl apply --server-side --force-conflicts -f manifests/rbac/clusterrole.yaml >/dev/null
extract_deployment_clusterrole | kubectl apply --server-side --force-conflicts -f - >/dev/null

step "Deploying controller image $IMAGE"
kubectl -n "$CONTROLLER_NS" scale "deployment/$CONTROLLER_DEPLOY" --replicas=0 >/dev/null
wait_until "old controller pod termination" 90 controller_pods_gone
kubectl -n "$CONTROLLER_NS" set image "deployment/$CONTROLLER_DEPLOY" "$ORIG_CONTAINER=$IMAGE" >/dev/null
kubectl -n "$CONTROLLER_NS" scale "deployment/$CONTROLLER_DEPLOY" --replicas="$ORIG_REPLICAS" >/dev/null
kubectl -n "$CONTROLLER_NS" rollout status "deployment/$CONTROLLER_DEPLOY" --timeout="${ROLLOUT_TIMEOUT}s" >/dev/null
wait_until "controller initial reconciliation" 90 controller_initialized
RUNNING_IMAGE="$(kubectl -n "$CONTROLLER_NS" get deployment "$CONTROLLER_DEPLOY" -o jsonpath="{.spec.template.spec.containers[?(@.name==\"$ORIG_CONTAINER\")].image}")"
[[ "$RUNNING_IMAGE" == "$IMAGE" ]] || fail "controller image is '$RUNNING_IMAGE', expected '$IMAGE'"
info "controller started with $RUNNING_IMAGE"

sleep 2
settle_baseline || fail "could not snapshot existing rules"
BASELINE_TAKEN=1
info "captured stable baseline of existing PortForwardRules and NATPolicyRules"

# ---------------------------------------------------------------------------
# Smoke resources
# ---------------------------------------------------------------------------
step "Creating smoke namespace and annotated Services"
kubectl delete namespace "$NS" --ignore-not-found --wait=true --timeout="${TIMEOUT}s" >/dev/null 2>&1 || true
kubectl create namespace "$NS" >/dev/null

kubectl apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: smoke-http
  namespace: $NS
spec:
  replicas: 1
  selector:
    matchLabels:
      app: smoke-http
  template:
    metadata:
      labels:
        app: smoke-http
    spec:
      containers:
        - name: nginx
          image: nginxinc/nginx-unprivileged:1.29-alpine
          ports:
            - name: http
              containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: smoke-http
  namespace: $NS
  annotations:
    unifi-port-forward.fiskhe.st/mapping: "${PORT_SVC}:http"
spec:
  type: LoadBalancer
  selector:
    app: smoke-http
  ports:
    - name: http
      port: 8080
      targetPort: 8080
      protocol: TCP
---
apiVersion: v1
kind: Service
metadata:
  name: smoke-udp
  namespace: $NS
  annotations:
    unifi-port-forward.fiskhe.st/mapping: "${PORT_SVC}:dns"
spec:
  type: LoadBalancer
  selector:
    app: smoke-http
  ports:
    - name: dns
      port: 5353
      targetPort: 5353
      protocol: UDP
EOF

wait_until "smoke-http LoadBalancer IP" "$TIMEOUT" service_has_ip smoke-http
wait_until "smoke-udp LoadBalancer IP" "$TIMEOUT" service_has_ip smoke-udp
LB_IP="$(kubectl -n "$NS" get service smoke-http -o jsonpath='{.status.loadBalancer.ingress[0].ip}')"
info "smoke-http LoadBalancer IP: $LB_IP"

wait_until "PortForwardCreated event for smoke-http" "$TIMEOUT" \
  has_event Service smoke-http PortForwardCreated "$NS/smoke-http"
wait_until "PortForwardCreated event for smoke-udp on same external port/protocol" "$TIMEOUT" \
  has_event Service smoke-udp PortForwardCreated "${PORT_SVC}(udp)"
info "TCP and UDP annotated Services on external port $PORT_SVC both reconciled"

if [[ -n "$PROBE_URL" ]]; then
  step "Probing $PROBE_URL"
  kubectl -n "$NS" rollout status deployment/smoke-http --timeout="$TIMEOUT"s >/dev/null
  PROBE_BODY="$(curl -fsS --max-time 10 "$PROBE_URL")"
  info "probe response: $(tr '\n' ' ' <<<"$PROBE_BODY" | cut -c1-120)"
fi

step "Testing PortForwardRule range expansion"
kubectl apply -f - >/dev/null <<EOF
apiVersion: unifi-port-forward.fiskhe.st/v1alpha1
kind: PortForwardRule
metadata:
  name: smoke-range
  namespace: $NS
spec:
  externalPort: "${RANGE_START}-${RANGE_END}"
  protocol: tcp
  destinationIP: "$LB_IP"
  destinationPort: "${RANGE_START}-${RANGE_END}"
  enabled: true
  interface: wan
  description: "upf smoke range"
EOF

wait_until "smoke-range Active" "$TIMEOUT" pfr_phase_is smoke-range Active
RANGE_STATUS="$(kubectl -n "$NS" get portforwardrule smoke-range -o json)"
RANGE_EXT="$(jq -r '.status.externalPorts // empty' <<<"$RANGE_STATUS")"
RANGE_IDS="$(jq -r '.status.routerRuleID // empty' <<<"$RANGE_STATUS")"
[[ "$RANGE_EXT" == "${RANGE_START}-${RANGE_END}" ]] || fail "smoke-range externalPorts is '$RANGE_EXT'"
for port in "$RANGE_START" "$((RANGE_START + 1))" "$RANGE_END"; do
  [[ "$RANGE_IDS" == *"portforwardrule/$NS/smoke-range:$port"* ]] \
    || fail "smoke-range routerRuleID '$RANGE_IDS' missing rule for port $port"
done
info "range expanded to: $RANGE_IDS"

step "Testing conflictPolicy=warn"
kubectl apply -f - >/dev/null <<EOF
apiVersion: unifi-port-forward.fiskhe.st/v1alpha1
kind: PortForwardRule
metadata:
  name: smoke-conflict
  namespace: $NS
spec:
  externalPort: $RANGE_START
  protocol: tcp
  destinationIP: "$LB_IP"
  destinationPort: $RANGE_START
  enabled: true
  interface: wan
  conflictPolicy: warn
  description: "upf smoke conflict"
EOF

wait_until "smoke-conflict conflict status" "$TIMEOUT" pfr_has_conflicts smoke-conflict
wait_until "PortConflict event for smoke-conflict" "$TIMEOUT" \
  has_event PortForwardRule smoke-conflict PortConflict ""
CONFLICT_COUNT="$(kubectl -n "$NS" get portforwardrule smoke-conflict -o json | jq '.status.conflicts | length')"
info "conflictPolicy=warn recorded $CONFLICT_COUNT conflict(s) and emitted PortConflict"

step "Testing enabled:false preservation"
kubectl apply -f - >/dev/null <<EOF
apiVersion: unifi-port-forward.fiskhe.st/v1alpha1
kind: PortForwardRule
metadata:
  name: smoke-disabled
  namespace: $NS
spec:
  externalPort: $PORT_DISABLED
  protocol: tcp
  destinationIP: "$LB_IP"
  destinationPort: $PORT_DISABLED
  enabled: false
  interface: wan
  description: "upf smoke disabled"
EOF

wait_until "smoke-disabled Active" "$TIMEOUT" pfr_phase_is smoke-disabled Active
DISABLED_VALUE="$(kubectl -n "$NS" get portforwardrule smoke-disabled -o jsonpath='{.spec.enabled}')"
[[ "$DISABLED_VALUE" == "false" ]] || fail "smoke-disabled spec.enabled changed to '$DISABLED_VALUE'"
info "enabled:false preserved and rule reached Active"

step "Testing PortForwardRule gatewayRef"
kubectl apply -f - >/dev/null <<EOF
apiVersion: unifi-port-forward.fiskhe.st/v1alpha1
kind: PortForwardRule
metadata:
  name: smoke-gw-pfr
  namespace: $NS
spec:
  externalPort: $PORT_GW_PFR
  protocol: tcp
  destinationPort: $GATEWAY_REF_PORT
  gatewayRef:
    name: $GATEWAY_REF_NAME
    namespace: $GATEWAY_REF_NS
  enabled: true
  interface: wan
  description: "upf smoke gatewayRef pfr"
EOF

wait_until "smoke-gw-pfr Active" "$TIMEOUT" pfr_phase_is smoke-gw-pfr Active
GW_PFR_STATUS="$(kubectl -n "$NS" get portforwardrule smoke-gw-pfr -o json)"
GW_PFR_ADDR="$(jq -r '.status.gatewayStatus.address // empty' <<<"$GW_PFR_STATUS")"
GW_PFR_DEST="$(jq -r '.status.gatewayStatus.destinationPorts // empty' <<<"$GW_PFR_STATUS")"
GW_PFR_ID="$(jq -r '.status.routerRuleID // empty' <<<"$GW_PFR_STATUS")"
[[ "$GW_PFR_ADDR" == "$GW_REF_ADDR" ]] || fail "smoke-gw-pfr gateway address '$GW_PFR_ADDR', want '$GW_REF_ADDR'"
[[ "$GW_PFR_DEST" == "$GATEWAY_REF_PORT" ]] || fail "smoke-gw-pfr destinationPorts '$GW_PFR_DEST', want '$GATEWAY_REF_PORT'"
[[ "$GW_PFR_ID" == *"portforwardrule/$NS/smoke-gw-pfr:$PORT_GW_PFR"* ]] || fail "smoke-gw-pfr routerRuleID '$GW_PFR_ID'"
info "gatewayRef PFR resolved $GW_PFR_ADDR:$GW_PFR_DEST and applied $GW_PFR_ID"

step "Testing NATPolicyRule gatewayRef"
kubectl apply -f - >/dev/null <<EOF
apiVersion: unifi-port-forward.fiskhe.st/v1alpha1
kind: NATPolicyRule
metadata:
  name: smoke-nat
  namespace: $NS
spec:
  wanInterface: "$WAN_INTERFACE"
  wanPort: $PORT_NAT
  protocol: tcp
  destinationPort: $GATEWAY_REF_PORT
  gatewayRef:
    name: $GATEWAY_REF_NAME
    namespace: $GATEWAY_REF_NS
  enabled: true
  description: "upf smoke nat"
EOF

wait_until "smoke-nat Active" "$TIMEOUT" nat_phase_is smoke-nat Active
NAT_STATUS="$(kubectl -n "$NS" get natpolicyrule smoke-nat -o json)"
NAT_IP="$(jq -r '.status.resolvedDestinationIP // empty' <<<"$NAT_STATUS")"
NAT_PORT="$(jq -r '.status.resolvedDestinationPort // empty' <<<"$NAT_STATUS")"
NAT_PROTO="$(jq -r '.status.resolvedProtocol // empty' <<<"$NAT_STATUS")"
NAT_IFACE="$(jq -r '.status.boundWANInterfaceName // empty' <<<"$NAT_STATUS")"
NAT_ID="$(jq -r '.status.routerRuleID // empty' <<<"$NAT_STATUS")"
[[ "$NAT_IP" == "$GW_REF_ADDR" ]] || fail "smoke-nat resolvedDestinationIP '$NAT_IP', want '$GW_REF_ADDR'"
[[ "$NAT_PORT" == "$GATEWAY_REF_PORT" ]] || fail "smoke-nat resolvedDestinationPort '$NAT_PORT', want '$GATEWAY_REF_PORT'"
[[ "$NAT_PROTO" == "tcp" ]] || fail "smoke-nat resolvedProtocol '$NAT_PROTO', want tcp"
[[ "$NAT_IFACE" == "$WAN_INTERFACE" ]] || fail "smoke-nat boundWANInterfaceName '$NAT_IFACE', want '$WAN_INTERFACE'"
[[ -n "$NAT_ID" ]] || fail "smoke-nat has empty routerRuleID"
info "NAT policy resolved $NAT_IP:$NAT_PORT/$NAT_PROTO via $NAT_IFACE (router ID: $NAT_ID)"

kubectl -n "$NS" delete natpolicyrule smoke-nat --wait=false >/dev/null
wait_until "smoke-nat deletion" "$TIMEOUT" resource_gone natpolicyrule smoke-nat
info "smoke-nat deleted (finalizer cleanup completed)"

step "Testing annotated Service deletion cleanup"
kubectl -n "$NS" delete service smoke-http --wait=false >/dev/null
wait_until "PortForwardDeleted event for smoke-http" "$TIMEOUT" \
  has_event Service smoke-http PortForwardDeleted "$NS/smoke-http"
wait_until "smoke-http service deletion" "$TIMEOUT" resource_gone service smoke-http
kubectl -n "$NS" delete service smoke-udp --wait=false >/dev/null
wait_until "PortForwardDeleted event for smoke-udp" "$TIMEOUT" \
  has_event Service smoke-udp PortForwardDeleted "$NS/smoke-udp"
wait_until "smoke-udp service deletion" "$TIMEOUT" resource_gone service smoke-udp
info "annotated Services deleted and cleanup events observed"

step "Deleting test PortForwardRules"
kubectl -n "$NS" delete portforwardrule smoke-range smoke-conflict smoke-disabled smoke-gw-pfr --wait=false >/dev/null
for rule in smoke-range smoke-conflict smoke-disabled smoke-gw-pfr; do
  wait_until "$rule deletion" "$TIMEOUT" resource_gone portforwardrule "$rule"
done
info "PortForwardRules deleted"

if [[ "$SKIP_GATEWAY_ANNOTATION" != "1" ]]; then
  step "Testing annotated Gateway lifecycle"
  kubectl apply -f - >/dev/null <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: smoke-gw
  namespace: $NS
  annotations:
    unifi-port-forward.fiskhe.st/mapping: "TCP:${PORT_GW_ANN}"
spec:
  gatewayClassName: $GATEWAY_CLASS
  listeners:
    - name: http
      protocol: HTTP
      port: 80
      allowedRoutes:
        namespaces:
          from: Same
EOF

  wait_until "smoke-gw status address" "$GATEWAY_TIMEOUT" gateway_has_address
  wait_until "smoke-gw controller finalizer" "$TIMEOUT" gateway_has_controller_finalizer
  wait_until "PortForwardsReconciled event for smoke-gw" "$TIMEOUT" \
    has_event Gateway smoke-gw PortForwardsReconciled ""
  GW_ANN_ADDR="$(kubectl -n "$NS" get gateway smoke-gw -o json \
    | jq -r '[.status.addresses[]? | select(.type == "IPAddress") | .value][0] // empty')"
  info "annotated Gateway resolved address $GW_ANN_ADDR and reconciled mapping TCP:$PORT_GW_ANN"

  kubectl -n "$NS" annotate gateway smoke-gw unifi-port-forward.fiskhe.st/mapping- >/dev/null
  wait_until "gateway finalizer removal after annotation removal" "$TIMEOUT" \
    gateway_lacks_controller_finalizer
  info "Gateway annotation removal cleaned up rules and removed controller finalizer"

  kubectl -n "$NS" delete gateway smoke-gw --wait=false >/dev/null
  wait_until "smoke-gw deletion" "$GATEWAY_TIMEOUT" resource_gone gateway smoke-gw
  info "smoke-gw deleted"
else
  step "Skipping annotated Gateway lifecycle (SMOKE_SKIP_GATEWAY_ANNOTATION=1)"
fi

step "Deleting smoke namespace"
kubectl delete namespace "$NS" --wait=false >/dev/null
wait_until "smoke namespace deletion" "$GATEWAY_TIMEOUT" namespace_gone
info "smoke namespace deleted"

echo
echo "Cluster smoke test passed."
echo "The cleanup trap will now restore the original controller image, manifests, and Argo CD sync policies."

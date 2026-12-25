#!/usr/bin/env bash
# Checks what the installed ADR-0009 (#251) policy decides for an NTNCellConfig author
# without, then with, get on the Secret. Needs the chart installed with its default actions.
set -euo pipefail

HELM=${HELM:-./bin/helm}
RELEASE=${HELM_RELEASE:-ntn-operators}
NS=credref-check
AS=system:serviceaccount:$NS:author
REFUSAL='references a Secret you cannot read'

binding=$(kubectl get validatingadmissionpolicybinding -l app.kubernetes.io/instance="$RELEASE" -o name)
policy=$(kubectl get "$binding" -o jsonpath='{.spec.policyName}')
role=

cleanup() {
  kubectl delete validatingadmissionpolicybinding "$NS" --ignore-not-found >/dev/null || true
  kubectl -n "$NS" delete ntncellconfigs --all --ignore-not-found --timeout=60s >/dev/null || true
  kubectl delete namespace "$NS" --ignore-not-found --timeout=60s >/dev/null || true
  [ -z "$role" ] || kubectl delete "$role" --ignore-not-found >/dev/null || true
}
trap cleanup EXIT

# The chart's own editor role, rendered under another release name so it cannot replace an installed one.
role=$("$HELM" template credref-check ./dist/chart --set rbacHelpers.enable=true \
  -s templates/rbac/ntncellconfig-editor-role.yaml | kubectl apply -f - -o name)
kubectl create namespace "$NS" >/dev/null
kubectl -n "$NS" create serviceaccount author >/dev/null
kubectl -n "$NS" create rolebinding author --clusterrole="${role#*/}" --serviceaccount="$NS:author" >/dev/null

# cell NAME [SECRET] prints an NTNCellConfig, with a remoteControl credential when SECRET is given.
cell() {
  local tls=
  [ -z "${2:-}" ] || tls="tls: {mode: mtls, secretName: $2}"
  cat <<EOF
apiVersion: ntn.operators.dev/v1alpha1
kind: NTNCellConfig
metadata: {name: $1}
spec:
  provider:
    type: ocudu
    remoteControl:
      endpoint: gnb.$NS.svc:8443
      $tls
  cellID: {plmn: "00101", nci: 6733824}
  ephemerisRef: absent
  ephemerisNoradID: 25544
  ntn:
    cellSpecificKoffset: 100
    ephemerisECEF: {posX: 1000000, posY: 2000000, posZ: 3000000, velX: 0, velY: 0, velZ: 0}
EOF
}

create() { cell new gnb-cred | kubectl --as="$AS" -n "$NS" create --dry-run=server -f -; }
update() {
  kubectl --as="$AS" -n "$NS" patch ntncellconfig stored --dry-run=server --type=merge \
    -p '{"spec":{"provider":{"remoteControl":{"tls":{"mode":"tls","secretName":"gnb-cred"}}}}}'
}

# expect warned|refused|allowed COMMAND. Policy and RBAC changes take a moment to apply, so it retries.
expect() {
  local want=$1 out rc
  shift
  for _ in $(seq 30); do
    rc=0
    out=$("$@" 2>&1) || rc=$?
    case $want in
      warned) [[ $rc == 0 && $out == *"$REFUSAL"* ]] ;;
      refused) [[ $rc != 0 && $out == *"$REFUSAL"* ]] ;;
      allowed) [[ $rc == 0 && $out != *"$REFUSAL"* ]] ;;
    esac && { echo "ok: $* is $want"; return 0; }
    sleep 1
  done
  echo "FAIL: $* should be $want, got exit $rc: $out" >&2
  return 1
}

grant() {
  kubectl -n "$NS" create role "read-$1" --verb=get --resource=secrets --resource-name="$1" >/dev/null
  kubectl -n "$NS" create rolebinding "read-$1" --role="read-$1" --serviceaccount="$NS:author" >/dev/null
}

# The chart's default actions warn and audit.
expect warned create
grant other-secret
expect allowed kubectl --as="$AS" -n "$NS" auth can-i get secrets/other-secret
expect warned create

# A second binding refuses in this namespace only; patching the installed one breaks helm upgrade.
kubectl create -f - >/dev/null <<EOF
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata: {name: $NS}
spec:
  policyName: $policy
  validationActions: [Deny]
  matchResources:
    namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: $NS}}
EOF
expect refused create
cell stored | kubectl --as="$AS" -n "$NS" create -f - >/dev/null
expect refused update
grant gnb-cred
expect allowed create
expect allowed update
kubectl -n "$NS" delete rolebinding read-gnb-cred >/dev/null
expect refused create

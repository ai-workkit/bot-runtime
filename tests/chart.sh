#!/usr/bin/env bash
# 차트를 렌더링해 검사한다. 클러스터와 컨테이너는 쓰지 않는다.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
values=tests/fixtures/chart-values.yaml
fail() { echo "실패: $*" >&2; exit 1; }
render() { helm template bot charts/bot-runtime -n bots -f "$values" "$@"; }
same() { [ "$2" = "$3" ] || { diff <(echo "$3") <(echo "$2") >&2 || true; fail "$1"; }; }

helm lint --strict charts/bot-runtime -f "$values" >"$tmp/lint" || { cat "$tmp/lint" >&2; exit 1; }
render >"$tmp/all.yaml"
get() { yq -Nr "select(.kind == \"Deployment\") | $1" "${from:-$tmp/all.yaml}" | sed '/^$/d'; } # yq는 다른 종류의 문서마다 빈 줄을 냄

# refuse <오류에 있어야 하는 말> <helm 인자>...
refuse() {
  local want=$1; shift
  if render "$@" >/dev/null 2>"$tmp/err"; then fail "받아들임: $*"; fi
  grep -qF -- "$want" "$tmp/err" || { cat "$tmp/err" >&2; fail "다른 이유로 거부함: $*"; }
}
digest=sha256:$(printf '0%.0s' $(seq 64))
refuse image/tag --set image.tag=git-0123456789ab
refuse image/tag --set "image.tag=latest@$digest"
refuse previousTags/0 --set "worker.previousTags={latest@$digest}"
refuse gateway/replicas --set gateway.replicas=10
refuse "'replicas' not allowed" --set dispatcher.replicas=2
refuse otlp/tracesURL --set otlp.tracesURL=http://collector.test/v1/traces
refuse otlp/tracesURL --set otlp.tracesURL=
refuse otlp/environment --set otlp.environment=langfuse-dev
refuse gateway/github/secret/name --set gateway.github.secret.name=
refuse publisher/temporalTLSSecret --set publisher.temporalTLSSecret=
refuse dispatcher/ontology/caSecret/name --set dispatcher.ontology.caSecret.name=
refuse codecServer/oidc/groups --set-json 'codecServer.oidc.groups=[]'
refuse worker/anthropicKey/name --set worker.anthropicKey.name=
refuse worker/queues/0/activity --set-json 'worker.queues=[{"name":"agent","workflow":1,"activity":1,"declarative":false}]'

# 파드마다 받는 비밀값. 여기에 없는 이름이 붙으면 다른 역할의 비밀값이 샌 것
secrets() { get '[.metadata.name, ([.spec.template.spec | .. | select(tag == "!!map") | (.secret, .secretKeyRef) | select(. != null) | .name] | unique | sort | join(" "))] | join(": ")' | sort; }
same "역할의 비밀값" "$(secrets)" "$(sort <<'T'
budget-api: bot-budget-api-db pgbouncer-tls
codec-server: oidc-tls temporal-codec
dispatcher: bot-dispatcher-db bot-dispatcher-tls ontology-tls pgbouncer-tls temporal-codec wltoken-signing
gateway: approval-tls bot-gateway-db gateway-approval gateway-github gateway-jira otlp-tls pgbouncer-tls
publisher: bot-publisher-db bot-publisher-tls ontology-tls pgbouncer-tls publisher-github publisher-ontology publisher-slack temporal-codec
record-worker: bot-worker-tls otlp-tls temporal-codec
worker-core-activity-0123456789ab: bot-worker-db bot-worker-tls pgbouncer-tls temporal-codec worker-anthropic
worker-core-workflow-0123456789ab: bot-worker-db bot-worker-tls pgbouncer-tls temporal-codec
worker-domain-platform-team-activity-0123456789ab: bot-worker-tls temporal-codec
worker-domain-platform-team-workflow-0123456789ab: bot-worker-db bot-worker-tls pgbouncer-tls temporal-codec
T
)"
same "역할의 DB 사용자" "$(get '[.metadata.name, (.spec.template.spec.containers[0].env[] | select(.name == "PGUSER") | .value)] | join(": ")' | sort)" "$(sort <<'T'
budget-api: bot_budget_api
codec-server
dispatcher
gateway: bot_gateway
publisher: bot_publisher
record-worker
worker-core-activity-0123456789ab: bot_worker
worker-core-workflow-0123456789ab: bot_worker
worker-domain-platform-team-activity-0123456789ab
worker-domain-platform-team-workflow-0123456789ab: bot_worker
T
)"
get '.spec.template.spec.containers[0].env[] | select(.name == "DATABASE_URL") | .value' | grep -q ' user=bot_dispatcher ' || fail "디스패처의 DB 사용자"

# 큰 이벤트 본문의 저장소. 기본은 꺼짐이고, 켜면 디스패처와 활동 워커만 자기 계정을 받음
if grep -niE 'claim[-_]s3' "$tmp/all.yaml"; then fail "켜지 않은 객체 저장소의 설정이 있음"; fi
claim=(--set claimS3.endpoint=http://s3.test:8333)
dispatcher_account=(--set claimS3.dispatcherAccount.name=claim-s3-dispatcher)
worker_account=(--set claimS3.workerAccount.name=claim-s3-worker)
refuse claimS3/workerAccount/name "${claim[@]}" "${dispatcher_account[@]}"
refuse claimS3/dispatcherAccount/name "${claim[@]}" "${worker_account[@]}"
refuse claimS3/workerAccount/name "${worker_account[@]}"
refuse claimS3/dispatcherAccount/name "${dispatcher_account[@]}"
refuse "Secret이 같음" "${claim[@]}" "${dispatcher_account[@]}" --set claimS3.workerAccount.name=claim-s3-dispatcher
claim+=("${dispatcher_account[@]}" "${worker_account[@]}")
refuse claimS3/endpoint "${claim[@]}" --set claimS3.endpoint=http://s3.test:8333/path
refuse claimS3/endpoint "${claim[@]}" --set claimS3.endpoint=http://user:pass@s3.test
refuse claimS3/bucket "${claim[@]}" --set claimS3.bucket=
refuse claimS3/workerAccount/secretKey "${claim[@]}" --set claimS3.workerAccount.secretKey=
render "${claim[@]}" --set claimS3.region=test-1 >"$tmp/claim.yaml"
same "객체 저장소의 계정" "$(from=$tmp/claim.yaml secrets)" "$(secrets | sed -E \
  -e 's/^(dispatcher: .*) ontology-tls/\1 claim-s3-dispatcher ontology-tls/' \
  -e 's/^(worker-.*-activity-[0-9a-f]+: .*bot-worker-tls)/\1 claim-s3-worker/')"
# shellcheck disable=SC2016  # $n과 $s는 yq의 변수
same "객체 저장소의 키 파일" "$(from=$tmp/claim.yaml get '.metadata.name as $n | .spec.template.spec.volumes[0].projected.sources[].secret |
  select(.name == "claim-s3-*") | .name as $s | .items[] | [$n, $s, .key, .path] | join(" ")')" "$(
  for role in dispatcher worker-domain-platform-team-activity-0123456789ab worker-core-activity-0123456789ab; do
    for key in access-key secret-key; do echo "$role claim-s3-${role%%-*} $key claim-s3/$key"; done
  done)"
# 이름은 프로세스가 읽는 것과 같아야 함. 일부만 있으면 프로세스가 시작하지 않음
env_names=$(sed -nE 's/^.*"(CLAIM_S3_[A-Z_]+)".*$/\1/p' claim/body.go | sort)
for role in dispatcher worker-core-activity-0123456789ab worker-domain-platform-team-activity-0123456789ab; do
  same "${role}의 객체 저장소 환경 변수" "$(from=$tmp/claim.yaml get "select(.metadata.name == \"$role\") | .spec.template.spec.containers[0].env[] |
    select(.name == \"CLAIM_S3_*\") | .name" | sort)" "$env_names"
done
same "객체 저장소의 환경 변수 값" "$(from=$tmp/claim.yaml get '.spec.template.spec.containers[0].env[] | select(.name == "CLAIM_S3_*") | .name + "=" + .value' | sort -u)" \
  "CLAIM_S3_ACCESS_KEY_FILE=/etc/bot-runtime/claim-s3/access-key
CLAIM_S3_BUCKET=bot-runtime-claim
CLAIM_S3_ENDPOINT=http://s3.test:8333
CLAIM_S3_REGION=test-1
CLAIM_S3_SECRET_KEY_FILE=/etc/bot-runtime/claim-s3/secret-key"
same "저장소를 프록시에서 뺀 역할" "$(from=$tmp/claim.yaml get 'select(.spec.template.spec.containers[0].env |
  any_c(.name == "NO_PROXY" and (.value | test(",s3\.test$")))) | .metadata.name')" worker-core-activity-0123456789ab

# 모든 파드의 이미지, 사용자, 읽기 전용 루트
same "이미지" "$(get .spec.template.spec.containers[].image | sort -u)" "ghcr.io/ai-workkit/bot-runtime:$(yq .image.tag "$values")"
same "파드의 보안 설정" "$(get '[.spec.template.spec.securityContext.runAsUser, .spec.template.spec.securityContext.runAsNonRoot,
  .spec.template.spec.automountServiceAccountToken, (.spec.template.spec.containers[0].securityContext |
  (.readOnlyRootFilesystem, .allowPrivilegeEscalation, .capabilities.drop[0]))] | join(" ")' | sort -u)" "65532 true false true false ALL"
same "꺼진 역할" "$(yq '{"image": .image}' "$values" | helm template bot charts/bot-runtime -f - | yq -N .kind)" ConfigMap
same "디스패처의 교체 방식" "$(get 'select(.metadata.name == "dispatcher") | .spec.strategy.type')" Recreate

# 새 태그로 올려도 앞 빌드의 워커가 남음
new=git-ba9876543210@sha256:$(printf 'b%.0s' $(seq 64))
same "앞 빌드의 워커" "$(render --set "image.tag=$new" --set "worker.previousTags={$(yq .image.tag "$values")}" |
  yq -Nr 'select(.metadata.name == "worker-core-workflow-*") | [.metadata.name, (.spec.template.spec.containers[0].image | split(":")[1]),
    (.spec.template.spec.containers[0].env[] | select(.name == "WORKER_BUILD_ID") | .value)] | join(" ")' | sed '/^$/d')" \
  "worker-core-workflow-ba9876543210 git-ba9876543210@sha256 ba9876543210
worker-core-workflow-0123456789ab git-0123456789ab@sha256 0123456789ab"

# 묶은 차트는 이미지 값을 주지 않아도 고정한 이미지를 씀
sh scripts/package-chart.sh "$new" "$tmp/out" >/dev/null
yq 'del(.image)' "$values" >"$tmp/no-image.yaml"
same "묶은 차트의 이미지" "$(helm template bot "$tmp/out/bot-runtime-0.1.0-git-ba9876543210.tgz" -f "$tmp/no-image.yaml" |
  yq -Nr 'select(.kind == "Deployment") | .spec.template.spec.containers[0].image' | sed '/^$/d' | sort -u)" "ghcr.io/ai-workkit/bot-runtime:$new"
if sh scripts/package-chart.sh git-ba9876543210 "$tmp/bad" >/dev/null 2>&1; then fail "다이제스트 없는 태그로 차트를 묶음"; fi
echo "차트 검사 통과"

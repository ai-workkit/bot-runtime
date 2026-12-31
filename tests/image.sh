#!/usr/bin/env bash
# 이미지를 만들고, 차트가 렌더링한 명령, 환경 변수, 파일 그대로 프로세스를 하나씩 띄워 준비 상태가 되는지 본다. 발행하지 않는다.
# 사용: internal/testenv/run.sh "$PWD/tests/image.sh"
# 차트와 다른 것: Temporal 개발 서버는 TLS를 받지 않아 TEMPORAL_TLS_*를 뺀다. 워커의 정의는 예제를 붙인다(이미지의 정의는 모두 꺼져 있음).
#   예산 API는 GitHub 대신 로컬 발급자에 붙이고 그 인증서를 믿게 한다. 주소, 허용 호스트, NO_PROXY가 다르다.
set -euo pipefail
cd "$(dirname "$0")/.."
: "${ITEST_POSTGRES_URL:?internal/testenv/run.sh로 실행해야 함}"
image=bot-runtime-test:$$
# 컨테이너에 붙일 폴더. macOS의 Docker VM은 홈 폴더 밖의 임시 폴더를 보지 못해 빈 폴더로 붙인다
mkdir -p bin
tmp=$(mktemp -d "$PWD/bin/image-test.XXXXXX")
app=
cleanup() {
  [ -z "$app" ] || docker rm -f "$app" >/dev/null 2>&1 || true
  docker image rm -f "$image" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT
fail() { echo "실패: $*" >&2; exit 1; }

arch=$(docker version --format '{{.Server.Arch}}')
sh scripts/build-image.sh "$arch" --load -q -t "$image" >/dev/null
[ "$(docker image inspect -f '{{.Config.User}}' "$image")" = 65532:65532 ] || fail "루트로 도는 이미지"
app=$(docker create "$image" none)
# 기반 이미지의 파일은 하위 폴더에만 있다
got=$(docker export "$app" | tar -tvf - | awk '/^-/ {print $NF}' | grep -E '^([^/]+|migrations/.+)$' | grep -vx .dockerenv | sort)
docker rm "$app" >/dev/null; app=
want=$({ ls "bin/image/$arch"; ls migrations/*.sql; } | sort)
[ "$got" = "$want" ] || { diff <(echo "$want") <(echo "$got") >&2 || true; fail "이미지에 든 파일이 다름"; }

# 앱은 Postgres 컨테이너의 네트워크에서 돈다. 서버 인증서가 127.0.0.1의 것이다
container() { docker ps -q --no-trunc --filter "publish=${1##*:}"; }
address=${ITEST_POSTGRES_URL#*@}
postgres=$(container "${address%%/*}")
temporal=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$(container "$ITEST_TEMPORAL_ADDRESS")")
sql() { docker exec "$postgres" psql -qX -v ON_ERROR_STOP=1 -h /tmp -U postgres "$@"; }
sql -c "CREATE DATABASE image OWNER runtime"
# codec-server와 예산 API가 시작할 때 읽는 발급자. 예산 API는 443 포트의 호스트 이름만 부른다. 앱은 이 컨테이너의 /etc/hosts를 함께 쓴다
docker exec -u 0 "$postgres" sh -c 'echo "127.0.0.1 oidc.test" >>/etc/hosts'
docker exec "$postgres" bash -euc 'mkdir -p /tmp/oidc/.well-known; cd /tmp/oidc
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=oidc.test -addext subjectAltName=DNS:oidc.test -keyout server.key -out server.crt 2>/dev/null
  i=https://oidc.test
  echo "{\"issuer\":\"$i\",\"jwks_uri\":\"$i/keys\",\"authorization_endpoint\":\"$i/auth\",\"token_endpoint\":\"$i/token\",\"id_token_signing_alg_values_supported\":[\"RS256\"]}" >.well-known/openid-configuration'
docker exec -d -w /tmp/oidc "$postgres" openssl s_server -quiet -WWW -accept 127.0.0.1:443 -cert server.crt -key server.key
docker exec "$postgres" cat /tmp/pg/server.crt /tmp/oidc/server.crt >"$tmp/ca.crt"
# 배포와 같이 이미지에 든 마이그레이션을 적용한다
app=$(docker create "$image" none)
docker cp -q "$app:/migrations" "$tmp/migrations"
docker rm "$app" >/dev/null; app=
password=${ITEST_POSTGRES_URL#*runtime:}
printf %s "${password%%@*}" >"$tmp/migrate-password"
port=${address%%/*}
PGHOST=127.0.0.1 PGPORT=${port##*:} PGDATABASE=image PGUSER=runtime PGSSLMODE=verify-full PGSSLROOTCERT=$tmp/ca.crt \
  MIGRATE_SERVICE=bot-runtime MIGRATE_RELEASE=image-test MIGRATE_PASSWORD_FILE=$tmp/migrate-password \
  "$ITEST_MIGRATE" up -dir "$tmp/migrations"

helm template bot charts/bot-runtime -n bots -f tests/fixtures/chart-values.yaml \
  --set database.host=127.0.0.1 --set database.name=image --set "temporal.address=$temporal:7233" --set temporal.namespace=default \
  --set budgetApi.oidc.issuerURL=https://oidc.test --set 'budgetApi.egress.allow={oidc.test}' --set 'noProxy=.svc\,.cluster.local\,oidc.test' >"$tmp/all.yaml"

hex=$(printf 'ab%.0s' $(seq 32))
# secret <Secret 이름> <키>: 역할이 읽을 값
secret() {
  case $1/$2 in
    */ca.crt) cat "$tmp/ca.crt" ;;
    bot-*-db/password) printf %s "$ITEST_ROLE_PASSWORD" ;;
    bot-*-tls/tls.*) ;; # TEMPORAL_TLS_*를 빼서 읽지 않음
    temporal-codec/*) printf '{"write":"test","keys":{"test":"%s"}}' "$(head -c 32 /dev/zero | openssl base64 -A)" ;;
    wltoken-signing/*) openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -pkeyopt ec_param_enc:named_curve |
      openssl pkcs8 -topk8 -nocrypt -outform DER | openssl base64 -A ;;
    gateway-approval/* | publisher-ontology/*) printf %s "$hex" ;;
    publisher-slack/*) printf 'xoxb-test' ;;
    gateway-github/* | gateway-jira/* | publisher-github/* | worker-anthropic/*) printf 'test-secret-value' ;;
    *) fail "모르는 비밀값 $1/$2" ;;
  esac
}

# start <Deployment>: 차트의 명령, 환경 변수, 파일로 앱을 띄움
start() {
  local dir=$tmp/$1 name value from key path mounts=() env=() command=()
  yq "select(.kind == \"Deployment\" and .metadata.name == \"$1\") | .spec.template.spec" "$tmp/all.yaml" >"$tmp/pod.yaml"
  mkdir -p "$dir/temporal"
  while IFS=$'\t' read -r from name key path; do
    if [ "$from" = secret ]; then secret "$name" "$key" >"$dir/$path"
    else KEY=$key yq -r 'select(.kind == "ConfigMap") | .data[strenv(KEY)]' "$tmp/all.yaml" >"$dir/$path"; fi
  done < <(yq -r '.volumes[0].projected.sources[] | to_entries | .[] | [.key, .value.name, .value.items[0].key, .value.items[0].path] | join("	")' "$tmp/pod.yaml")
  chmod -R a+rX "$dir"
  # 탭은 빈 칸을 합쳐서 |로 나눈다. 값은 |가 들어도 되게 끝에 둔다
  while IFS='|' read -r name from key value; do
    case $name in TEMPORAL_TLS_*) continue ;; esac
    [ -z "$from" ] || value=$(secret "$from" "$key")
    env+=(-e "$name=$value")
  done < <(yq -r '.containers[0].env[] | [.name, .valueFrom.secretKeyRef.name // "", .valueFrom.secretKeyRef.key // "", .value // ""] | join("|")' "$tmp/pod.yaml")
  while IFS= read -r value; do command+=("$value"); done < <(yq -r '.containers[0].command[]' "$tmp/pod.yaml")
  case $1 in
    worker-*) mounts=(-v "$PWD/handler/example/bots:/bots:ro") ;;
    budget-api) env+=(-e SSL_CERT_FILE=/etc/bot-runtime/database-ca.crt) ;;
  esac
  app=$(docker run -d --network "container:$postgres" --read-only --cap-drop ALL --security-opt no-new-privileges \
    -v "$dir:/etc/bot-runtime:ro" ${mounts[@]+"${mounts[@]}"} "${env[@]}" --entrypoint "${command[0]}" "$image" ${command[@]+"${command[@]:1}"})
}

# probe: 차트의 준비 상태 검사를 한 번 함
probe() {
  local port path
  # shellcheck disable=SC2016 # yq의 변수
  port=$(yq -r '.containers[0] | .readinessProbe as $p | (.ports[] | select(.name == ($p.httpGet.port // $p.tcpSocket.port)) | .containerPort)' "$tmp/pod.yaml")
  path=$(yq -r '.containers[0].readinessProbe.httpGet.path // ""' "$tmp/pod.yaml")
  docker exec "$postgres" bash -euc 'exec 3<>"/dev/tcp/127.0.0.1/$0"; [ -n "$1" ] || exit 0
    printf "GET %s HTTP/1.0\r\n\r\n" "$1" >&3; read -r _ code _ <&3; [ "$code" = 200 ]' "$port" "$path" 2>/dev/null
}

# 정의가 없는 core 큐는 띄우지 않는다
for name in $(yq -Nr 'select(.kind == "Deployment") | .metadata.name' "$tmp/all.yaml" | sed '/^$/d;/^worker-core-/d'); do
  start "$name"
  deadline=$((SECONDS + 30))
  until probe; do
    if [ "$SECONDS" -ge "$deadline" ] || [ "$(docker inspect -f '{{.State.Running}}' "$app")" != true ]; then
      docker logs "$app" >&2; fail "$name: 준비 상태가 되지 않음"
    fi
    sleep 0.3
  done
  sleep "$(yq -r '.spec.minReadySeconds' <(yq "select(.kind == \"Deployment\" and .metadata.name == \"$name\")" "$tmp/all.yaml"))"
  [ "$(docker inspect -f '{{.State.Running}}' "$app")" = true ] || { docker logs "$app" >&2; fail "$name: 준비 상태가 된 뒤 끝남"; }
  docker stop -t 30 "$app" >/dev/null
  code=$(docker inspect -f '{{.State.ExitCode}}' "$app")
  [ "$code" = 0 ] || { docker logs "$app" >&2; fail "$name: SIGTERM 뒤 종료 코드 $code"; }
  docker rm "$app" >/dev/null; app=
  echo "준비 상태: $name"
done
echo "이미지 검사 통과"

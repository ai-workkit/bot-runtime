# 서비스 이미지와 차트

이슈 [#179](https://github.com/ai-workkit/bot-runtime/issues/179). bot-deploy가 하위 차트로 더함

## 이미지

- `ghcr.io/ai-workkit/bot-runtime` 하나에 `gateway`, `dispatcher`, `worker`, `publisher`, `codec-server`, `budget-api`가 들어 있음. 역할은 차트의 `command`가 정함
  - 정의(`/bots`)와 마이그레이션(`/migrations`)을 읽는 프로세스가 모두 같은 커밋이어야 함. 이미지를 나누면 다이제스트 여섯을 맞춰야 함
  - 이미지에 비밀값이 없어 실행 파일이 함께 있어도 역할 사이에 새는 것이 없음. 역할의 권한은 파드에 붙는 Secret과 DB 사용자가 가름
- 사용자 65532, 셸 없음. 읽기 전용 루트에서 돎
- 기반은 `distroless/static`. Slack, GitHub, 모델 API의 인증서를 시스템 인증서로 확인함
- 정의를 고치면 새 이미지를 배포해야 함. 디스패처가 정의를 30초마다 다시 읽는 기능은 이 배포에서 쓰이지 않음

## 차트

`charts/bot-runtime`. 역할마다 `enabled`가 있고 기본은 모두 꺼짐. 켠 역할의 필수 값이 비면 렌더링이 실패함

| Deployment | 받는 비밀값 | DB 사용자 |
|---|---|---|
| `gateway` | DB 비밀번호, 웹훅 서명 비밀값 둘, Slack 앱 토큰, 승인 게이트의 호출자 키 | `bot_gateway` |
| `dispatcher` | DB 비밀번호, Temporal 인증서, 페이로드 키, 워크로드 토큰의 서명 키. [`claimS3`](#큰-이벤트-본문의-저장소)를 켜면 객체 저장소에 쓰고 지우는 계정 | `bot_dispatcher` |
| `worker-<큐>-workflow-<커밋>` | DB 비밀번호, Temporal 인증서, 페이로드 키 | `bot_worker` |
| `worker-<큐>-activity-<커밋>` | Temporal 인증서, 페이로드 키. 켜진 선언형 정의가 있는 큐(`declarative: true`)만 DB 비밀번호와 모델 키를 더 받음. `claimS3`를 켜면 객체 저장소를 읽는 계정 | `bot_worker` |
| `record-worker` | Temporal 인증서, 페이로드 키 | 없음 |
| `publisher` | DB 비밀번호, Temporal 인증서, 페이로드 키, Slack 봇 토큰, GitHub 토큰, 온톨로지 키 | `bot_publisher` |
| `codec-server` | 페이로드 키 | 없음 |
| `budget-api` | DB 비밀번호 | `bot_budget_api` |

- 이미지 태그는 `git-<커밋 12자>@sha256:<다이제스트>`만 받음. `latest`와 다이제스트 없는 태그는 렌더링이 실패함
- Secret은 이름과 키만 받음. 파일로 붙이고, 디스패처의 DB 비밀번호만 `PGPASSWORD`로 줌(접속 문자열에 넣지 않음)
- `agent` 큐의 활동 워커는 이 차트로 띄우지 못함. bot-guard 런처와 샌드박스가 있는 호스트가 필요함([계약](rt-agent.md)). 이 큐의 워크플로 워커는 띄울 수 있고 두 워커의 `WORKER_BUILD_ID`가 같아야 함
- 네트워크 정책은 두지 않음. bot-deploy가 구성요소의 라벨로 만듦
- 마이그레이션을 적용하기 전에 [DB 역할](../db-roles.md)이 모두 있어야 함. 켜지 않는 `budget-api`의 `bot_budget_api`와 이 차트가 띄우지 않는 화면 QA 워커의 `bot_external_worker`, 온톨로지 수집기의 `bot_ontology_collector`도 없으면 권한 마이그레이션이 실패함

## 큰 이벤트 본문의 저장소

128KiB를 넘는 본문을 [객체 저장소](rt-claim.md)에 두는 설정. 이슈 [#206](https://github.com/ai-workkit/bot-runtime/issues/206). 기본은 꺼짐이고 그런 이벤트는 작업이 되지 않음

```yaml
claimS3:
  endpoint: http://bot-platform-s3-all-in-one:8333
  bucket: bot-runtime-claim
  dispatcherAccount: {name: claim-s3-dispatcher}
  workerAccount: {name: claim-s3-worker}
```

- 버킷과 Secret의 이름은 [bot-deploy의 계정](https://github.com/ai-workkit/bot-deploy/blob/main/docs/design/secrets.md#객체-저장소의-계정)과 같음. 키 이름의 기본값도 그쪽의 `access-key`, `secret-key`
- 디스패처와 모든 큐의 활동 워커만 받음. 워크플로 워커와 `record-worker`에는 붙이지 않음
- 렌더링이 실패하는 값: 계정 하나만 줌, 두 계정이 같은 Secret, `endpoint` 없이 계정만 줌
- 앞 빌드의 활동 워커(`previousTags`)도 같은 설정을 받음

켜기 전에 있어야 할 것

1. 디스패처의 `DescribeWorkflowExecution`을 허용하는 Temporal 서버 이미지([bot-deploy #200](https://github.com/ai-workkit/bot-deploy/pull/200)부터). **이 이미지를 먼저 배포함.** 없으면 본문은 쓰이지만 정리가 `경보 claim`으로 끝나 객체가 지워지지 않고 쌓임
2. 두 Secret과 버킷, SeaweedFS를 다시 시작해 읽힌 계정
3. 디스패처와 활동 워커에서 객체 저장소로 가는 네트워크 정책(bot-deploy). 없으면 디스패처가 시작하지 못함

값 하나가 디스패처와 워커를 함께 바꾸므로 [워커 먼저](rt-claim.md#설정)의 순서는 배포를 둘로 나눠 지킴

| | 켤 때 | 끌 때 |
|---|---|---|
| 첫 배포 | `claimS3`를 채우고 `dispatcher.enabled: false` | `dispatcher.enabled: false` |
| 기다림 | 활동 워커가 모두 바뀔 때까지 | 돌던 실행이 끝날 때까지. 먼저 끄면 본문을 읽지 못한 실행이 실패함 |
| 둘째 배포 | `dispatcher.enabled: true` | `claimS3`를 비우고 `dispatcher.enabled: true` |

디스패처가 멈춘 동안 이벤트는 inbox에 남고 다시 뜨면 이어서 시작함.

## 워커의 교체

시작한 실행은 끝까지 같은 빌드 id의 워커가 받으므로([배포 중 실행 보호](rt-queues.md#배포-중-실행-보호)) 이미지마다 Deployment를 따로 둠. 빌드 id는 태그의 커밋

1. `image.tag`를 새 태그로 바꾸고 지금 태그를 `worker.previousTags`에 더해 배포. 새 워커가 뜨고 앞 워커는 남음
2. `temporal worker deployment set-current-version`으로 새 빌드 id를 현재 버전으로 정함. 차트가 하지 않음
3. 앞 버전의 실행이 모두 끝나면(`drained`) `previousTags`에서 뺌

`previousTags`에 적지 않고 태그만 바꾸면 앞 워커가 바로 내려가 돌던 실행이 멈춘 채 남음.

## 준비 상태

- 관문은 8080 포트, codec-server와 budget-api는 `/healthz`, 나머지는 지표 주소의 `/metrics`
- 지표 주소는 Temporal에 연결하기 전에 열림. Temporal에 닿지 못한 프로세스는 SDK의 연결 상한 안에 끝나므로 `minReadySeconds: 10`으로 그때까지 준비된 것으로 세지 않음

## bot-deploy에 넘기는 것

`image.yml`을 `main`에서 직접 실행하면(`workflow_dispatch`) 이미지와 차트를 발행하고 작업 요약에 `git-<커밋>@sha256:<다이제스트>`와 차트 버전 `0.1.0-git-<커밋 12자>`를 적음. 차트의 기본값에 그 다이제스트가 들어 있어 bot-deploy는 차트 버전 하나만 고정함. PR과 `main` push는 만들어 검사만 함

하위 차트로 더하는 PR이 맞출 것

| 일 | 까닭 |
|---|---|
| `dispatcher`, `record-worker`, `codec-server`, `budget-api`의 네트워크 경로 | 관문, 워커, 게시기는 `bot-platform/egress` 라벨로 이미 있음. 디스패처는 DB로 가는 길만 있음 |
| Temporal, Collector, 온톨로지, 승인 게이트로 가는 경로 | 아직 없음 |
| 게시기의 Temporal 클라이언트 인증서 | `bot-dispatcher-tls`, `bot-worker-tls`만 있음 |
| `https`로 받는 Collector | 관문과 기록 워커가 루프백이 아닌 평문 주소를 거부함 |
| 관문의 지표 9090 수집 | `bot-platform/metrics: temporal-sdk` 라벨은 Temporal SDK 지표를 내는 파드만 가짐 |
| `egress-budget-api` 프록시 | 예산 API를 켤 때 |
| 디스패처와 활동 워커에서 객체 저장소(8333)로 가는 경로 | `claimS3`를 켤 때. 활동 워커는 `bot-platform/egress: worker`와 `bot-runtime/mode: activity` 라벨로 고름 |

## 테스트

| 확인하는 것 | 테스트 |
|---|---|
| `latest`와 다이제스트 없는 태그, 빠진 필수 값 거부. 역할마다 받는 비밀값과 DB 사용자. 읽기 전용 루트와 사용자. 앞 빌드의 워커가 남음. `claimS3`는 기본에서 아무것도 더하지 않고, 켜면 디스패처와 활동 워커가 자기 계정만 받음. 묶은 차트의 이미지 | `tests/chart.sh` |
| 이미지에 든 파일과 사용자. 차트가 렌더링한 명령, 환경 변수, 파일로 띄운 프로세스가 준비 상태가 되고 SIGTERM에 0으로 끝남. 이미지에 든 마이그레이션의 적용 | `internal/testenv/run.sh "$PWD/tests/image.sh"` |

`tests/image.sh`가 보지 않는 것

- 실제 GitHub의 토큰 발급자. 예산 API는 이름이 `oidc.test`인 로컬 발급자에 붙임
- Temporal mTLS. 개발 서버가 받지 않아 `TEMPORAL_TLS_*`를 뺌
- 이미지에 든 정의로 도는 워커. 정의가 모두 꺼져 있어 예제 정의를 붙임
- 선언형 활동 워커, `claimS3`를 켠 프로세스, 쿠버네티스 안에서의 동작

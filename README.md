# bot-runtime

ai-workkit 봇들이 함께 쓰는 실행 런타임이다. 봇 하나는 이 런타임 위에 올리는 정의(트리거, 프롬프트, 허용 도구, 동작, 예산)와 그 봇 고유 로직으로 이뤄지고, 봇마다 프로세스를 띄우지 않는다. 봇이 수백 개로 늘어도 수신, 중복 제거, 예산, 기록, 승인 연결은 여기 한 곳에서 한다.

결정 문서: [언어 선택](docs/decisions/0001-언어-선택.md), [공용 런타임](docs/decisions/0002-공용-런타임.md). Postgres·Temporal 운영과 사내·로컬 배포는 `bot-deploy` 저장소의 ADR-0004·0005·0006.

## 구조와 기술

<!-- archdeck:figure -->
<a href="README-diagrams/bot-runtime-tech.svg#gh-light-mode-only"><img alt="bot-runtime의 구조와 기술" src="README-diagrams/bot-runtime-tech.svg"></a><a href="README-diagrams/bot-runtime-tech.dark.svg#gh-dark-mode-only" style="display:none"><img alt="bot-runtime의 구조와 기술" src="README-diagrams/bot-runtime-tech.dark.svg"></a>

<details><summary>dg</summary>

```dg
fig bot-runtime-tech "bot-runtime의 구조와 기술" box=row
cols a b c d e
rows r1 r2 r3
zone rt "bot-runtime" kind=ours : gateway pg dispatcher temporal worker agent publisher
node src "이벤트 출처" "Slack, GitHub, Jira" icon=org col=a row=r1
node gateway "관문" "net/http, coder/websocket" icon=gateway col=b row=r1
node pg "inbox, 예산, 게시 기록" "Postgres 18, pgx" icon=storage col=b row=r2
node dispatcher "디스패처" "Go, robfig/cron" icon=pipeline col=b row=r3
node temporal "작업 큐, 워크플로" "Temporal, AES-GCM 코덱" icon=topic col=c row=r2
node worker "처리기·선언형 워커" "Temporal Go SDK" icon=server col=d row=r1
node agent "에이전트 워커" "bot-guard, 코딩 에이전트 CLI" icon=agent col=d row=r2
node publisher "게시기" "Temporal Go SDK, goldmark" icon=endpoint col=d row=r3
node onto "제안 접수" "ontology API" icon=approve col=a row=r3
node model "모델" "Anthropic API" icon=model col=e row=r2
node trace "실행 기록" "Langfuse" icon=metrics col=e row=r1
node dest "게시할 곳" "Slack, GitHub" icon=org col=e row=r3
src -> gateway "WebSocket, 웹훅" k=ctrl
gateway -> pg "event.v1"
pg -> dispatcher "SQL" k=rule
dispatcher -> temporal "task.v1"
dispatcher -> onto "HTTP, JWT" k=ctrl
temporal -> worker "task.v1"
temporal -> agent "task.v1"
temporal -> publisher "output.v1"
worker -> model "HTTPS" k=ctrl
agent -> model "HTTPS" k=ctrl
worker -> trace "OTLP" k=ctrl
publisher -> dest "HTTPS" k=ctrl
legend line data "데이터"
legend line rule "읽기"
legend line ctrl "운영 전"
```

</details>
<!-- /archdeck:figure -->

「운영 전」은 코드와 테스트는 있지만 실제 상대와 아직 잇지 않은 연결이다. 차트의 역할은 모두 기본값이 꺼짐이다.

| 무엇 | 기술 | 쓰는 곳 |
|---|---|---|
| 언어 | Go | 모든 역할. 이미지 하나에 실행 파일을 함께 넣음 |
| 워크플로와 작업 큐 | Temporal(Go SDK), 페이로드는 AES-GCM으로 암호화 | `dispatch/`, `workflow/`, `worker/`, `publish/`, `codec/` |
| 저장 | Postgres 18, pgx | `inbox/`, `budget/`, `publish/`, `migrations/` |
| 큰 이벤트 본문 | S3 호환 저장소, AWS SDK for Go v2 | `claim/` |
| 수신 | `net/http` 웹훅, coder/websocket(Slack Socket Mode) | `gateway/` |
| 모델 호출 | Anthropic Go SDK. 에이전트는 bot-guard 샌드박스 안의 Claude Code나 Codex CLI | `model/`, `worker/agent/` |
| 정의와 경계 형식 | YAML, JSON Schema | `botdef/`, `schema/`, `bots/` |
| 인증 | JWT(golang-jwt), OIDC(go-oidc) | `wltoken/`, `internal/oidcbearer/` |
| 관측 | OpenTelemetry(OTLP), Prometheus 지표 | `runrecord/`, `gateway/telemetry/`, `internal/sdkmetrics/` |
| 배포 | distroless 이미지, Helm 차트 | `Dockerfile`, `charts/bot-runtime/` |

## 하는 일

- 관문: Slack은 용도별 앱 셋의 Socket Mode 연결(바깥으로 여는 WebSocket)로, GitHub(10초)·Jira는 웹훅으로 받는다. `(출처, 중복 키)` 고유 제약으로 중복을 거른 뒤 Postgres inbox에 넣고 ack한다
- 디스패처: inbox 이벤트를 정의의 `triggers`로 봇에 나누고 워크플로 ID(봇 ID + 이벤트 키)로 Temporal 워크플로를 시작한다
- 워커: 봇별·전체 동시 실행 상한, 하루 실행 수·토큰·비용 상한을 지키며 실행한다. 실행 종류는 선언형(프롬프트 + 도구), 처리기(Go), 에이전트(bot-guard 샌드박스 안 CLI), 외부(전용 작업 큐 워커)
- 게시기: 워커 출력을 검사해 원래 스레드·PR에만 게시한다
- 봇 사이 상한: 방 단위 모든 봇 합산 발언, 반론 스레드 발언과 진동 감지
- 정의 검사: `botdef lint`가 스키마, 도구·동작 등록부, `data_scope`, 예산 합을 CI에서 확인한다

## 하지 않는 일

- 승인 판단. bot-approval이 한다
- 변경 실행(이슈 생성, PR 열기, promote, IP 차단). bot-guard 실행기가 한다
- 봇 고유 판정 규칙. 각 봇의 처리기나 프롬프트에 둔다
- 샌드박스 없는 에이전트 실행

## 폴더

| 경로 | 내용 | 상태 |
|---|---|---|
| `.github/workflows/ci.yml` | 이 저장소 CI(정의 검사 포함) | 있음 |
| `.github/workflows/integration.yml`, `Makefile`, `internal/testenv/` | 통합 테스트 실행(`make itest`)과 테스트용 DB·네임스페이스·버킷 | 있음 |
| `.github/workflows/registry.yml` | 액션 등록부의 고정 커밋이 뒤처졌는지 매일 확인 | 있음 |
| `.github/workflows/bots.yml`, `tools/botdiff/` | 정의 변경 PR의 버전·상향 요약, 상향 승인 확인 | 있음 |
| `.github/workflows/migrations.yml`, `.github/workflows/migrations-rerun.yml`, `tools/migrations/` | PR의 마이그레이션 번호를 최신 기준 브랜치와 대조, `main`의 `migrations/`가 바뀌면 열린 PR의 대조를 다시 실행([규칙](#마이그레이션-번호)) | 있음 |
| `.github/workflows/eval.yml`, `eval/`, `cmd/boteval/` | 선언형 정의의 고정 사례 평가 | 있음. 도구를 쓰는 정의는 실제 모델로 평가하지 못함 |
| `.github/CODEOWNERS` | 정의와 공용 경로의 리뷰 담당 | 있음 |
| `docs/decisions/` | ADR | 있음 |
| `schema/` | `bot.v1`, `event.v1`, `task.v1`, `output.v1`, `wltoken.v1` JSON Schema | 있음 |
| `botdef/`, `cmd/botdef/` | 정의 읽기·검사, `botdef lint` | `botdef lint`(스키마·의미 검사, 등록부 대조), `botdef version`, 버전으로 커밋을 찾는 `botdef locate` 있음 |
| `examples/bots/` | 정의 예시 3개(선언형, 처리기형, 에이전트형) | 있음 |
| `examples/proxy/` | 온톨로지 저장된 질의를 부르는 bot-guard 프록시의 설정 예시 | 있음 |
| `registry/` | 도구 등록부(`tools.yaml`), 액션 등록부(`actions.json`)와 생성기(`genactions`) | 있음 |
| `gateway/`, `cmd/gateway/` | 웹훅 서명 검증과 출처별 수신([GitHub](docs/design/tasks/rt-github.md), [Jira](docs/design/tasks/rt-jira.md)), Slack Socket Mode 수신([계약](docs/design/tasks/rt-slack-socket.md))과 버튼 전달([계약](docs/design/tasks/rt-slack-interact.md)), 수신 span과 일일 집계([계약](docs/design/tasks/rt-gw-record.md)) | 있음 |
| `tools/replay/` | GitHub 전송 기록에서 받아 둔 delivery를 관문으로 재생 | 있음 |
| `tools/loadgen/` | 로컬 관문에 합성 이벤트를 보내 ack 지연과 중복을 재고 부하용 봇 정의를 만드는 도구([사용법](tools/loadgen/README.md)) | 있음 |
| `event/` | 받은 값으로 `event.v1` 만들기, 본문의 구분(`data`)과 출처 채우기 | 있음 |
| `task/` | `task.v1`과 `output.v1` 만들기·읽기, 게시 대상과 표시 대조, 쓰기 제안의 승인자 확인, 다른 언어용 골든 파일([계약](docs/design/tasks/rt-task.md)) | 있음 |
| `tools/ajvcases/` | `task/testdata/cases.json`에서 `approval`을 뺀 사례를 Ajv로 판정해 기대값과 비교 | 있음 |
| `codec/`, `cmd/codec-server/` | Temporal 페이로드 암호화, 두 변환기를 채운 연결(`Dial`), Web UI·CLI용 복호화 서버([계약](docs/design/tasks/rt-codec.md)) | 있음. `cmd/worker`가 `Dial`로 연결 |
| `claim/` | 128KiB를 넘는 값을 암호화해 객체 저장소에 쓰고 참조로 바꾸기, 해시를 확인하는 읽기, 보관 기간이 지난 객체 정리([계약](docs/design/tasks/rt-claim.md)) | 있음. 이벤트 본문에 씀. 활동의 결과에 쓰는 것은 계획 |
| `testdata/codec/` | 다른 언어 구현이 받아 가는 페이로드 암호화 테스트 벡터 | 있음 |
| `testdata/external/` | 전용 작업 큐 워커(ui-qa)의 활동 인자·결과·오류 골든 벡터와 옮길 정의([계약](docs/design/tasks/rt-uiqa.md)) | 있음. 워커 코드는 [ui-qa 저장소의 `worker/`](https://github.com/ai-workkit/ui-qa/tree/main/worker). 배포는 계획 |
| `wltoken/`, `testdata/wltoken/` | 봇 워크로드 토큰 `wltoken.v1` 발급·검증, 다른 구현용 검증 벡터([계약](docs/design/tasks/rt-wltoken.md)) | 있음. 디스패처가 제안을 낼 때와 질의 토큰을 부탁받을 때 발급 |
| `querytoken/` | 온톨로지 질의 토큰을 디스패처가 실행마다 발급하고, 부탁한 워커의 일회용 키로 감싸 주는 활동과 Workflow Update([계약](docs/design/tasks/rt-querytoken.md)) | 있음. 기본은 꺼짐. 배포에 필요한 Temporal 권한과 bot-guard가 아직 없음 |
| `propose/` | 처리기의 제안을 디스패처가 봇의 토큰으로 온톨로지 제안 API에 내는 활동([계약](docs/design/tasks/rt-propose.md)) | 있음 |
| `inbox/`, `migrations/` | inbox 테이블과 중복 제거, 커서 뒤 읽기([계약](docs/design/tasks/rt-inbox.md)), 출처별 중복 키와 소비자 커서, 30일 보관([계약](docs/design/tasks/rt-dedupe.md)) | 있음. 관문이 정리를 6시간마다 부름 |
| `netout/` | 외부 API를 부르는 HTTP 클라이언트. 허용 호스트 검사, 프록시 실패 분류와 지표([계약](docs/design/tasks/rt-egress.md)) | 있음. 관문이 Slack에, 워커와 평가가 모델에, 게시기가 Slack과 GitHub에 씀 |
| `dispatch/`, `cmd/dispatcher/` | 정의 색인과 라우팅, 정의 다시 읽기([계약](docs/design/tasks/rt-route.md)), 봇 그룹별 작업 큐와 워커 설정([계약](docs/design/tasks/rt-queues.md)), 워크플로 시작([계약](docs/design/tasks/rt-wfid.md)), 봇 차단과 실행 취소([계약](docs/design/tasks/rt-killswitch.md)) | 있음. 시작한 실행은 `workflow/`의 `task.v1`이 받음 |
| `schedule/` | 정의의 예약 트리거를 Temporal Schedule로 등록·갱신·삭제, 예약 실행의 작업 만들기([계약](docs/design/tasks/rt-schedule.md)) | 있음. `dispatcher run`이 1분마다 맞춤 |
| `budget/` | 봇별·전체 동시 실행 상한과 자리 회수([계약](docs/design/tasks/rt-slots.md)), 하루 실행 수·비용과 실행당 상한, 밖에서 도는 봇용 예산 API([계약](docs/design/tasks/rt-budget.md)), 하루 비용 상한에 닿은 봇의 자동 멈춤 | 있음. 선언형 활동이 자리의 임대를 갱신함. 워크플로가 실행마다 하루 실행 수를 셈. 선언형 활동이 모델 요청마다 비용을 예약하고 정산함. 에이전트 활동은 실행 전체를 예약하고 CLI가 알려 준 사용량으로 정산함. API를 띄우는 프로세스는 `cmd/budget-api` |
| `cmd/budget-api/` | GitHub Actions에서 도는 봇의 예산 예약과 정산을 받는 서버. OIDC 토큰의 워크플로로 봇을 정함([계약](docs/design/tasks/rt-budget.md#cmdbudget-api)) | 있음. 부르는 봇과 배포는 계획 |
| `handler/` | Go 처리기 인터페이스, 처리기를 실행하는 활동, 에이전트에 일을 맡기는 `Delegate`, 예제 처리기 `pr-size`([계약](docs/design/tasks/rt-handler.md)), work-bot을 잇는 `handler/workbot`([계약](docs/design/tasks/rt-workbot.md)), deploy-check를 잇는 `handler/deployverify`([계약](docs/design/tasks/rt-deployverify.md)), ops-board를 잇는 `handler/opsboard`([계약](docs/design/tasks/rt-opsboard.md)) | 있음. `handler/workbot`은 스레드 읽기가 없어 워커에 등록하지 않음. 코드 질문을 에이전트에 맡기는 코드는 있으나 분류기와 도구가 돌려준 객체의 목록이 없어 켜지 못함. `handler/deployverify`는 Job을 만들 권한이 없어 등록하지 않음. `handler/opsboard`는 알림 저장소와 지표 접속이 없어 등록하지 않음 |
| `worker/agent/` | bot-guard 샌드박스 안에서 에이전트 CLI를 실행하고 정의의 도구를 `bot-guard mcp`로 연결하는 활동([계약](docs/design/tasks/rt-agent.md)) | 있음 |
| `model/` | 모델 제공자 인터페이스와 Anthropic 구현([계약](docs/design/tasks/rt-decl.md#모델-제공자)) | 있음 |
| `worker/declarative/` | 선언형 정의의 모델 호출과 도구 루프를 실행하는 활동, bot-guard 도구 프록시 클라이언트([계약](docs/design/tasks/rt-decl.md)) | 있음. 온톨로지 질의는 `WORKER_QUERY_*`가 있을 때만 켜짐 |
| `workflow/` | [task.v1 워크플로](docs/design/tasks/rt-task-workflow.md), 히스토리가 길어진 실행을 신호와 상태를 잃지 않고 새 실행으로 넘기기([계약](docs/design/tasks/rt-can.md)) | 있음. 제안을 내고 승인 카드를 올린 뒤 결정과 실행 결과를 기다리고, 승인된 리뷰는 게시기로 올림 |
| `runrecord/`, `cmd/reconcile-expect/` | 실행마다 `record.Run` 기록, 정의 목록에서 대사 기대 목록 만들기와 하루치 대사([계약](docs/design/tasks/rt-record.md)) | 있음. 대사를 하루 한 번 돌리는 프로세스는 계획 |
| `tests/e2e/`, `.github/workflows/probe-image.yml` | 이벤트에서 실행 기록까지의 통합 테스트, 배포한 스택에 예제 이벤트 1건을 보내는 [확인 이미지](docs/design/tasks/rt-record.md#스모크-확인-이미지) | 있음. bot-deploy 스모크 연결은 계획 |
| `tests/chaos/` | Temporal, Postgres, 워커를 멈췄다 살린 뒤 이벤트마다 실행과 게시가 하나인지 보는 테스트([결과](tests/chaos/README.md)) | 있음 |
| `tests/roles/` | 마이그레이션이 프로세스 역할에 준 권한을 [권한 표](docs/design/db-roles.md)와 대조 | 있음 |
| `cmd/worker/` | 큐 하나를 받는 워커. `WORKER_MODE=workflow`면 `task.v1` 워크플로, 아니면 `agent` 큐는 에이전트 활동, `record` 큐는 실행 기록, 나머지는 처리기와 선언형 활동([워커](#워커)) | 있음 |
| `publish/`, `cmd/publisher/` | 출력 검사, Slack 글·GitHub 댓글, 승인 카드와 승인된 리뷰의 게시, 방마다 모든 봇을 합친 끼어들기 상한, 예산 알림과 버튼 결과([계약](docs/design/tasks/rt-publish.md), [게시기](#게시기)) | 있음 |
| `bots/` | 봇 정의. 디렉터리마다 CODEOWNERS 줄 | 정의 5개 있음. 선언형 정의와 평가 사례는 아직 없음 |
| `docs/measurements/` | 측정 결과 | 있음(Linux 재측정은 빈 표) |
| `internal/signedhttp/` | 승인 게이트와 온톨로지에 요청을 보내는 클라이언트 | 있음. 관문, 게시기, 디스패처가 씀 |
| `internal/oidcbearer/` | `Authorization`의 OIDC 토큰 확인 | 있음. codec-server와 예산 API가 씀 |
| `internal/sdkmetrics/`, `internal/gcmetrics/`, `internal/metricsserver/` | 워커, 디스패처, 게시기의 Temporal SDK 지표, 관문의 지표([계약](docs/design/tasks/rt-gw-record.md#지표)), 모두의 GC 지표를 `/metrics`로 내기 | 있음 |
| `Dockerfile`, `charts/bot-runtime/`, `scripts/`, `.github/workflows/image.yml` | 서비스 이미지와 차트를 만들고 검사([계약](docs/design/tasks/rt-image.md), [이미지와 차트](#이미지와-차트)) | 있음. 아직 발행하지 않음 |
| `bench/dispatcher/` | 최소 디스패처 스파이크(Go·Rust)와 부하 도구 | 있음 |

## 관문

`POST /webhooks/github`와 `POST /webhooks/jira`로 받은 웹훅의 서명과 허용 목록을 확인하고 inbox에 커밋한 뒤에만 성공으로 답한다. GitHub은 202, Jira는 200이다. 나머지 응답 코드는 [GitHub](docs/design/tasks/rt-github.md#처리-순서)과 [Jira](docs/design/tasks/rt-jira.md#응답) 계약에 있다.

Slack은 앱마다 Socket Mode 연결을 하나 열어 받고, 이벤트를 inbox에 커밋한 뒤에만 ack한다. 연결과 재연결 규칙은 [계약](docs/design/tasks/rt-slack-socket.md)에 있다. 승인 버튼은 bot-approval의 승인 게이트로 넘기고 기록 버튼은 inbox에 넣는다. 승인이 반영되지 않았거나 모르는 버튼이면 ack하지 않아 누른 사람에게 Slack의 오류가 보인다. 승인 진행 수나 거부 이유는 게시기가 누른 사람에게만 보이는 글로 보낸다([버튼 계약](docs/design/tasks/rt-slack-interact.md)).

| 환경 변수 | 값 |
|---|---|
| `GATEWAY_LISTEN` | 받을 주소. 기본값 `127.0.0.1:8080` |
| `GATEWAY_METRICS_ADDRESS` | Prometheus 지표를 낼 주소. 예: `0.0.0.0:9090`. 비면 열지 않음. 웹훅 주소와 달라야 함([지표](docs/design/tasks/rt-gw-record.md#지표)) |
| `GATEWAY_DATABASE_PASSWORD_FILE` | DB 비밀번호 파일 |
| `PGHOST`, `PGPORT`, `PGUSER`, `PGDATABASE`, `PGSSLMODE` | 나머지 DB 접속 정보. 운영의 `PGSSLMODE`는 `verify-full` |
| `GATEWAY_GITHUB_SECRET_FILE` | GitHub 웹훅 비밀값 파일 |
| `GATEWAY_GITHUB_REPOS` | 받을 저장소. `소유자/저장소`를 쉼표로 구분 |
| `GATEWAY_JIRA_SECRET_FILE` | Jira 웹훅 비밀값 파일 |
| `GATEWAY_JIRA_SITE` | Jira 사이트의 호스트. 예: `example.atlassian.net` |
| `GATEWAY_JIRA_PROJECTS` | 받을 프로젝트 키를 쉼표로 구분 |
| `GATEWAY_SLACK_APP_TOKEN_FILES` | Slack 앱마다 앱 수준 토큰(`xapp-`) 파일 하나. 쉼표로 구분. 비면 Slack을 받지 않음 |
| `GATEWAY_SLACK_RECORD_ACTIONS` | inbox에 넣을 기록 버튼의 `action_id`를 쉼표로 구분. 여기 없는 버튼은 거부 |
| `GATEWAY_APPROVAL_URL` | 승인 게이트 주소. `https`만 받고 루프백 주소만 `http` 허용. 비면 승인 버튼을 거부하고, 게시기가 실행할 [승인 문서](docs/design/tasks/rt-publish.md#승인-문서를-받는-길)를 넘기지 않는다 |
| `GATEWAY_APPROVAL_KEY_FILE` | 승인 게이트의 `runtime` 호출자 키 파일(16진 64자). 주소가 있으면 필수 |
| `GATEWAY_APPROVAL_CA_FILE` | 승인 게이트 인증서를 확인할 CA(PEM). 비면 시스템 인증서 |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | span을 보낼 전체 주소(`/v1/traces`까지). 평문 `http`는 루프백만 됨. 비면 시작하지 않음 |
| `LANGFUSE_TRACING_ENVIRONMENT` | [Langfuse의 환경 이름](docs/design/tasks/rt-record.md#langfuse의-환경-이름). 비면 보내지 않음 |
| `EGRESS_ALLOW` | 관문이 부를 외부 호스트. 공백 없이 쉼표로 구분. Slack을 받으면 `slack.com`과 Socket Mode WebSocket 호스트가 있어야 하고 `slack.com`이 없으면 시작하지 않음. [bot-deploy의 `gateway` 목록](https://github.com/ai-workkit/bot-deploy/blob/main/egress-allow.yaml)과 같은 값 |
| `HTTPS_PROXY`, `NO_PROXY` | Slack으로 나가는 아웃바운드 프록시. `http://<호스트>:<포트>` 형식만 받음. 없으면 직접 연결 |

- 시작할 때와 그 뒤 6시간마다 30일이 지난 inbox 파티션과 중복 키를 지운다. 정리에 실패하거나 읽지 않은 이벤트가 있어 파티션을 지우지 못하면 `경보 inbox:`로 시작하는 `ERROR` 로그를 낸다([30일 보관](docs/design/tasks/rt-dedupe.md#30일-보관))
- GitHub과 Jira의 비밀값, 사이트, 허용 목록 가운데 하나라도 비면 시작하지 않는다
- Slack은 앱당 동시 연결이 10개까지라 관문 레플리카를 9개 이하로 둔다. 연결을 바꾸는 동안 한 레플리카가 둘을 쓴다
- GitHub 웹훅의 Content type은 `application/json`으로 둔다
- 로컬에서는 웹훅을 직접 받지 않고 GitHub의 전송 기록을 재생한다. 웹훅 관리 권한이 있는 토큰이 필요하다

```sh
gh api repos/<소유자>/<저장소>/hooks/<웹훅 id>/deliveries/<delivery id> > /tmp/delivery.json
go run ./tools/replay -secret-file <비밀값 파일> /tmp/delivery.json
```

- `replay`는 기록의 delivery id를 그대로 쓰므로 두 번째부터 `duplicate`다. 새 이벤트로 넣으려면 파일의 `X-GitHub-Delivery`를 바꾼다
- 비공개 저장소의 전송 기록은 이 저장소에 커밋하지 않는다

## Temporal 접속

디스패처, 워커, 게시기, `reconcile-expect -check`는 같은 코드(`codec`의 `Dial`)로 접속하고 같은 환경 변수를 읽는다.

| 환경 변수 | 값 |
|---|---|
| `TEMPORAL_TLS_SERVER_CA_CERT_PATH` | frontend 인증서에 서명한 CA 파일(PEM) |
| `TEMPORAL_TLS_CLIENT_CERT_PATH` | 클라이언트 인증서 파일(PEM) |
| `TEMPORAL_TLS_CLIENT_KEY_PATH` | 클라이언트 키 파일(PEM) |
| `TEMPORAL_TLS_SERVER_NAME` | frontend 인증서의 이름. bot-deploy는 `temporal-frontend` |

- 넷을 모두 주면 mTLS, 모두 비우면 평문(로컬 개발용). 일부만 주거나 파일을 읽지 못하면 시작하지 않는다
- 클라이언트 인증서와 키는 TLS 악수마다 다시 읽는다. 파일을 바꾸면 다음 접속부터 새 인증서를 쓴다. 바꾸는 도중에 읽어 둘이 어긋나면 그 접속만 실패하고 다시 시도할 때 새로 읽는다
- CA 파일은 시작할 때 한 번만 읽는다. CA를 바꾸면 프로세스를 다시 시작해야 한다
  - 키가 다른 CA로 바꾼 서버에는 다시 시작하기 전까지 새 접속이 실패한다. frontend도 CA 목록을 시작할 때만 읽어 함께 재시작하는 작업이다
  - 같은 키로 CA를 갱신해도 읽어 둔 CA가 만료되기 전에 다시 시작해야 한다

## Temporal 페이로드 암호화

워크플로 입력, 활동 결과, 신호, 메모, 오류 문구를 AES-256-GCM으로 암호화해 Temporal에 보낸다. 키가 없거나 키 파일이 잘못되면 프로세스가 시작하지 않는다. 형식과 암호화하지 않는 값은 [계약](docs/design/tasks/rt-codec.md)에 있다.

- Temporal 연결은 `codec.Load`로 만든 코덱의 `Dial`로만 한다. 다른 곳에서 `client.Dial`을 부르면 `TestOnlyCodecDials`가 실패한다
- 키 파일은 JSON 한 줄이다. 쓰는 키(`write`)와 읽는 키(`keys`)를 함께 두고 시작할 때 한 번 읽는다

```sh
openssl rand -base64 32 | jq -Rc --arg id 2026-12 '{write: $id, keys: {($id): .}}'
```

- 키 교체는 90일마다 한다. 단계마다 확인할 것은 [키 교체](docs/design/tasks/rt-codec.md#키-교체)를 따른다

`cmd/codec-server`는 Web UI와 CLI가 부르는 `POST /encode`, `POST /decode` 서버다. OIDC 토큰, 그룹, 네임스페이스가 맞는 요청만 처리한다. TLS는 앞단 프록시가 종료한다.

| 환경 변수 | 값 |
|---|---|
| `TEMPORAL_CODEC_KEYRING_FILE` | 키 파일. 코덱을 쓰는 다른 프로세스도 같은 이름을 쓴다 |
| `CODEC_LISTEN_ADDRESS` | 받을 주소. 기본값 없음 |
| `CODEC_NAMESPACE` | 받을 Temporal 네임스페이스. 운영은 `bot-runtime` |
| `CODEC_WEB_ORIGIN` | Web UI의 출처. `https://<호스트>` 하나. 비면 CORS 헤더를 보내지 않는다 |
| `OIDC_ISSUER_URL` | 토큰 발급자 |
| `CODEC_OIDC_AUDIENCE` | 토큰의 `aud` |
| `CODEC_OIDC_GROUPS` | 허용할 그룹. 쉼표로 구분 |

## 정의 검사와 버전

```sh
go run ./cmd/botdef lint <정의 디렉터리들의 상위 디렉터리>
go run ./cmd/botdef version <정의 디렉터리>
```

- `lint`는 상위 디렉터리의 `runtime.yaml`을 읽는다. 파일이 없으면 실패한다
- [`examples/bots/runtime.yaml`](examples/bots/runtime.yaml)의 `max_total_concurrency: 64`는 예시값이다. 측정하거나 운영에서 정한 값이 아니다

```yaml
max_total_concurrency: 64        # 모든 정의의 budget.max_concurrency 합 상한
internal_providers: [in-house]   # data_scope: customer가 쓸 수 있는 모델 제공자. 없으면 모두 외부로 본다
```

- 의미 검사: 디렉터리 이름과 `id` 일치, `id` 중복, 프롬프트 파일, `customer`의 외부 모델, 에이전트를 쓰는 정의의 30분 상한, schedule `name` 중복·cron·시간대, 전체 동시 실행 합(꺼진 봇 포함), 작업 큐 규칙, 심볼릭 링크
- `version`은 정의 디렉터리 내용의 SHA-256 앞 16자다. 점으로 시작하는 이름은 빼고 경로(NFC)와 줄바꿈(LF)을 맞춰 운영체제가 달라도 같다

## 정의 변경 PR

- `ci.yml`이 정의를 검사하고(`botdef lint`), `bots.yml`의 `approval`이 버전과 상향 항목을 실행 요약에 적은 뒤 승인을 확인한다
- 상향: `actions` 추가, `data_scope` 변경, `budget` 항목 하나라도 증가(선택 항목은 추가와 삭제도), 바꾸기 전이나 뒤가 `tier: core`, `bots/runtime.yaml`의 `max_total_concurrency` 증가와 `internal_providers` 추가
  - 새 정의는 동작과 예산이 0인 정의와 비교하므로 늘 상향이다. id를 바꾸거나 지웠다 다시 만들어 예산을 올리는 경로를 막는다
- 상향이면 마지막 커밋에 소유 팀 1명과 런타임 담당 1명의 승인이 있어야 통과한다. 두 팀에 모두 속한 사람도 한 번만 센다
  - `bots/runtime.yaml`은 런타임 담당이 소유 팀이라 런타임 담당 2명의 승인이 있어야 한다
- 상향이 아닌 변경의 소유 팀 승인은 CODEOWNERS가 맡는다. 브랜치 보호의 「코드 소유자 리뷰 필수」를 켜야 강제된다
- `approval`은 base 브랜치의 `tools/botdiff`를 실행하고 PR은 읽기만 한다. PR이 고친 검사 코드, `go.mod`, 빌드 캐시는 그 PR의 판정에 쓰이지 않는다
  - 정의를 base의 스키마와 등록부로 검사한다. 새 필드, 도구, 액션을 쓰는 정의는 스키마·등록부 변경을 먼저 병합한 뒤 올린다
- 워크플로 파일은 PR의 것이 실행된다. `bots.yml`을 고치거나 `approval`이라는 job을 새 워크플로로 넣는 변경은 `.github/` 코드 소유자 리뷰로 막는다. 브랜치 보호의 「코드 소유자 리뷰 필수」를 켜야 강제된다(ai-workkit/bot-runtime#65)
  - `pull_request_target`은 쓰지 않는다. `bots.yml`은 base의 것으로 고정되지만 같은 이름의 job을 넣는 변경은 남아 코드 소유자 리뷰가 그대로 필요하다
- `approval` job과 그 단계에는 `continue-on-error`를 값과 관계없이 쓰지 않는다. 이 키가 있으면 `botdiff`가 실패해도 `approval`이 성공으로 표시될 수 있어 `tools/botdiff`의 테스트가 거부한다
- PR의 base를 바꾸면 `approval`과 `check`가 새 base로 다시 실행된다. 제목이나 본문만 고쳐도 같은 이벤트라 다시 실행된다
  - base가 기본 브랜치가 아닌 PR의 결과는 `approval-other-base`로 남는다. base를 바꾼 뒤 이전 실행을 다시 돌려도 `approval`이 바뀌지 않는다
- `ci.yml`의 `check`와 `integration.yml`의 `itest`에는 job의 `if`, `needs`, `continue-on-error`와 단계의 `continue-on-error`, `if`를 쓰지 않는다. 건너뛴 job은 실패로 표시되지 않는다
  - 예외는 `check`의 `bot definitions` 단계에 있는 `if: hashFiles('cmd/botdef/main.go') != ''` 하나다. 값이 다르면 거부한다
  - `tools/botdiff`의 테스트가 검사한다. `make itest`도 이 테스트를 실행해 `check`가 건너뛰어진 PR은 `itest`가 실패한다
- 팀 구성원은 [`tools/botdiff/teams.yaml`](tools/botdiff/teams.yaml)에 GitHub 로그인으로 적는다. 승인은 base 브랜치의 파일로 확인한다
- 새 정의는 `.github/CODEOWNERS`에 `/bots/<id>/` 줄을 함께 넣는다. 줄이 없거나, 뒤의 줄이 덮어쓰거나, 소유자가 `owner` 팀(`tier: core`면 런타임 담당 팀) 구성원이 아니면 실패한다
- Go 파일이 있는 새 최상위 디렉터리와 `cmd/` 아래 새 프로그램은 `.github/CODEOWNERS`에 자기 경로 줄을 함께 넣는다. 줄이 없거나, 뒤의 줄이 덮어쓰거나, 소유자가 런타임 담당 팀 구성원이 아니면 `tools/botdiff`의 테스트가 실패한다
- 리뷰를 내거나 취소하면 `approval-recheck`가 `approval`을 다시 실행한다. fork에서 온 PR은 토큰이 읽기 전용이라 Actions 화면에서 직접 다시 실행한다

## 디스패처 실행

```sh
DATABASE_URL=<접속 문자열> TEMPORAL_ADDRESS=<호스트:포트> TEMPORAL_NAMESPACE=<네임스페이스> TEMPORAL_CODEC_KEYRING_FILE=<키 파일> \
  go run ./cmd/dispatcher run -bots <정의 디렉터리들의 상위 디렉터리> -settings <설정 JSON 파일>
```

- 이벤트마다 봇의 워크플로를 [작업 큐](docs/design/tasks/rt-queues.md#이름-규칙)로 시작하고, 1분마다 정의의 예약을 Temporal Schedule에 맞추고, 예약 실행에 작업을 준다
- 위 명령의 환경 변수가 하나라도 없으면 시작하지 않는다. [키 파일](#temporal-페이로드-암호화)은 워커와 같은 것을 쓴다. mTLS는 [Temporal 접속](#temporal-접속) 설정을 더한다
- `run`은 [SDK 지표](docs/design/tasks/rt-queues.md#큐-대기-시간)를 `DISPATCHER_METRICS_ADDRESS`(기본 `0.0.0.0:9090`)의 `/metrics`로 낸다. 주소를 열지 못하면 시작하지 않는다. 같은 호스트에서 워커나 게시기를 함께 띄우면 주소를 다르게 준다. `cancel`은 지표 주소를 열지 않는다
- `SIGTERM`을 받으면 새 작업을 받지 않고, 받은 예약 작업을 10초까지 끝낸 뒤 종료 코드 0으로 끝난다. 예약 실행에 작업을 주는 워커가 되살아날 수 없는 오류로 멈추면 종료 코드 1로 끝난다
- 네임스페이스에 정의가 다른 디스패처를 함께 띄우지 않는다. 서로의 예약을 지운다
- `DISPATCHER_ONTOLOGY_URL`과 `DISPATCHER_WLTOKEN_KEY_FILE`이 있으면 봇의 제안을 온톨로지에 낸다. 비면 제안을 낸 실행만 실패한다. 값은 [제안 제출 계약](docs/design/tasks/rt-propose.md#디스패처-설정)에 있다
- `DISPATCHER_QUERY_TOKENS=on`이면 같은 키로 온톨로지 질의 토큰도 발급한다. 비면 부탁한 실행만 실패한다. 규칙은 [질의 토큰 계약](docs/design/tasks/rt-querytoken.md)에 있다
- `CLAIM_S3_*`가 있으면 128KiB를 넘는 이벤트 본문을 객체 저장소에 두고 지난 본문을 지운다. 없으면 그런 이벤트는 작업이 되지 않는다. 값과 켜는 순서는 [큰 본문 계약](docs/design/tasks/rt-claim.md#설정)에 있다
- 규칙은 [시작 계약](docs/design/tasks/rt-wfid.md#dispatcher-run)과 [예약 계약](docs/design/tasks/rt-schedule.md)에 있다

## 라우팅 미리 보기

```sh
DATABASE_URL=<접속 문자열> go run ./cmd/dispatcher preview -bots <정의 디렉터리들의 상위 디렉터리> -settings <설정 JSON 파일>
```

- 저장된 커서 뒤의 inbox 이벤트가 어느 봇으로 가는지 로그로 냄. 작업을 시작하지 않고 커서도 옮기지 않음
- 설정 파일은 Slack 앱 id와 정의의 `config.<이름>` 값을 가짐. 형식과 로그의 뜻은 [라우팅 계약](docs/design/tasks/rt-route.md)

## 봇 멈추기

배포 없이 세 동작을 따로 한다. `DATABASE_URL`은 라우팅 미리 보기와 같다.

```sh
go run ./cmd/dispatcher block   -bot <봇 id> -scope start -by <누가> -reason <이유> -bots <정의 디렉터리들의 상위 디렉터리>
go run ./cmd/dispatcher block   -bot <봇 id> -scope unapproved -by <누가> -reason <이유> -bots <정의 디렉터리들의 상위 디렉터리>
go run ./cmd/dispatcher cancel  -bot <봇 id> -by <누가> -reason <이유>
go run ./cmd/dispatcher unblock -bot <봇 id> -scope <start|unapproved> -by <누가>
go run ./cmd/dispatcher blocks
```

- `start`는 새 실행, `unapproved`는 사람 승인이 없는 게시와 쓰기를 막고 `cancel`은 진행 중인 실행을 취소한다. 봇 id 자리의 `'*'`는 모든 봇이다
- 막는 동안 온 이벤트는 버린다. 차단을 풀어도 다시 실행하지 않는다
- 하루 비용 상한에 닿은 봇은 다음 UTC 자정까지 `start`가 자동으로 걸린다. 그 전에 다시 켜려면 `unblock`으로 푼다
- 동작마다의 규칙은 [계약](docs/design/tasks/rt-killswitch.md)에 있다

## 워커

`cmd/worker`는 프로세스 하나가 큐 하나를 받는다. `WORKER_MODE`를 비우면 활동 워커이고 `WORKER_TASK_QUEUE`가 받을 활동을 정한다. 에이전트를 나머지와 함께 띄우는 설정은 없다.

| `WORKER_TASK_QUEUE` | 받는 활동 | 띄우는 곳 |
|---|---|---|
| `agent` | 에이전트(`agent.run`), 처리기가 맡긴 일(`agent.delegate`) | bot-guard 런처와 정책이 있는 샌드박스 호스트 |
| `record` | 모든 큐의 실행 기록(`runrecord.write`) | 그 밖의 호스트. 모델 키와 DB가 필요 없다 |
| `core`, `domain-<팀>` | Go 처리기(`handler.run`), 선언형(`declarative.run`) | 그 밖의 호스트. 런처가 필요 없다 |

### 워크플로 워커

디스패처와 예약이 시작한 `task.v1`은 `WORKER_MODE=workflow`로 띄운 별도 프로세스가 받는다([계약](docs/design/tasks/rt-task-workflow.md#권한과-프로세스)). 정의에서 나온 큐마다(`agent`, `external-<id>` 포함) 하나 이상 띄운다.

```sh
WORKER_MODE=workflow WORKER_TASK_QUEUE=domain-platform-team BOTS_DIR=bots \
WORKER_BUILD_ID=<커밋> WORKER_DATABASE_PASSWORD_FILE=<파일> WORKER_BUDGET_FILE=<파일> \
TEMPORAL_ADDRESS=<호스트:포트> TEMPORAL_NAMESPACE=<이름> TEMPORAL_CODEC_KEYRING_FILE=<파일> \
go run ./cmd/worker
```

- 더 필요한 값은 `PG*`와 [예산 설정 파일](docs/design/tasks/rt-budget.md#설정-파일)(`WORKER_BUDGET_FILE`)이다
- 모델 키(`WORKER_ANTHROPIC_KEY_FILE`), `WORKER_TOOL_PROXY`, `WORKER_QUERY_*`, `AGENT_*`, 게시기의 토큰 변수가 하나라도 있으면 시작하지 않는다
- `record`, `publisher`, `dispatcher` 큐와 정의에서 나오지 않는 큐는 거부한다. `WORKER_MODE`는 비우거나 `workflow`여야 한다
- 같은 큐의 활동 워커와 같은 이미지, 같은 `WORKER_BUILD_ID`로 띄우고 둘 다 뜬 뒤에 현재 버전을 정한다

### 활동 워커


| 환경 변수 | 필수 | 값 |
|---|---|---|
| `TEMPORAL_ADDRESS` | 예 | Temporal 주소. `호스트:포트` |
| `TEMPORAL_NAMESPACE` | 예 | 네임스페이스 |
| `TEMPORAL_TLS_*` | mTLS 서버면 넷 모두 | [Temporal 접속](#temporal-접속) |
| `WORKER_TASK_QUEUE` | 예 | 작업을 받을 큐. 이름은 [큐 규칙](docs/design/tasks/rt-queues.md#이름-규칙)을 따른다 |
| `BOTS_DIR` | 예 | 정의 디렉터리들의 상위 디렉터리 |
| `TEMPORAL_CODEC_KEYRING_FILE` | 예 | [키 파일](#temporal-페이로드-암호화). 없거나 잘못되면 시작하지 않는다 |
| `WORKER_BUILD_ID` | `record` 말고 모두 | 워커 이미지를 만든 커밋. 큐 이름이 배포 이름인 [배포 버전](docs/design/tasks/rt-queues.md#배포-중-실행-보호)의 빌드 id가 된다 |
| `WORKER_METRICS_ADDRESS` | 아니요 | [SDK 지표](docs/design/tasks/rt-queues.md#큐-대기-시간)를 `/metrics`로 낼 주소. 기본 `0.0.0.0:9090`. 열지 못하면 시작하지 않는다 |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | `agent`, `record`만 | span을 보낼 전체 주소 |
| `LANGFUSE_TRACING_ENVIRONMENT` | 아니요. `agent`, `record`만 읽음 | [Langfuse의 환경 이름](docs/design/tasks/rt-record.md#langfuse의-환경-이름) |
| `CLAIM_S3_*` | `record` 말고 선택 | 128KiB를 넘는 이벤트 본문을 읽는 [저장소 설정](docs/design/tasks/rt-claim.md#설정). 디스패처보다 먼저 켠다 |
| `AGENT_*` | `agent`만 | [에이전트 워커 설정](docs/design/tasks/rt-agent.md#워커-설정) |
| `WORKER_DATABASE_PASSWORD_FILE`, `WORKER_BUDGET_FILE`, `PG*` | `agent`와 켜진 선언형 정의가 있는 큐 | 예산 DB와 단가 |
| `WORKER_ANTHROPIC_KEY_FILE`, `EGRESS_ALLOW`, `WORKER_TOOL_PROXY` | 켜진 선언형 정의가 있는 큐만 | [선언형 워커 설정](docs/design/tasks/rt-decl.md#워커-설정) |
| `WORKER_QUERY_GUARD`, `WORKER_QUERY_CONFIG`, `WORKER_QUERY_DIR` | 온톨로지 질의를 쓰는 선언형 정의가 있는 큐만 | 셋을 함께 준다. [질의 토큰 설정](docs/design/tasks/rt-querytoken.md#설정) |

- `kind`가 `handler`나 `declarative`인 정의가 쓰지 않는 큐면 시작하지 않는다. 오타가 난 이름과 `external-<id>` 큐가 여기서 걸린다
- `agent` 큐는 `kind: agent`나 에이전트에 일을 맡기는 처리기 정의가 하나도 없으면 시작하지 않는다
- 워커를 띄운 뒤 배포가 그 빌드 id를 큐의 현재 버전으로 정해야 작업이 온다. 정하는 명령은 [배포 순서](docs/design/tasks/rt-queues.md#배포-중-실행-보호)에 있다
- 켜진 `kind: handler` 정의의 `entry`가 [`cmd/worker/handlers.go`](cmd/worker/handlers.go)에 없으면 시작하지 않는다
- 처리기를 더하는 순서는 [처리기 계약](docs/design/tasks/rt-handler.md#처리기를-더하는-순서)에 있다

## 게시기

`cmd/publisher`는 `publisher` 큐의 게시 활동을 받는다. 게시 대상은 inbox의 이벤트에서 다시 정하고, 검사에 걸린 글은 올리지 않는다. 검사와 오류는 [계약](docs/design/tasks/rt-publish.md)에 있다.

| 환경 변수 | 값 |
|---|---|
| `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`, `TEMPORAL_CODEC_KEYRING_FILE` | [워커](#워커)와 같음 |
| `TEMPORAL_TLS_*` | [Temporal 접속](#temporal-접속) |
| `BOTS_DIR` | 정의 디렉터리들의 상위 디렉터리 |
| `PUBLISHER_SETTINGS_FILE` | 디스패처와 같은 [설정 JSON](docs/design/tasks/rt-route.md) |
| `PUBLISHER_DATABASE_PASSWORD_FILE` | DB 비밀번호 파일. 나머지 접속 정보는 `PGHOST` 같은 libpq 변수 |
| `PUBLISHER_SLACK_TOKEN_FILES` | 앱마다 봇 토큰(`xoxb-`) 파일 하나. `chat=<파일>,notify=<파일>`. 앱은 `chat`, `approval`, `notify` |
| `PUBLISHER_GITHUB_TOKEN_FILE` | 댓글과 리뷰를 쓰는 GitHub 토큰 파일 |
| `PUBLISHER_APPROVAL_KEYS_FILE` | 승인 문서의 공개 키. `{"<key_id>": "<base64url 공개 키>"}` |
| `PUBLISHER_APPROVAL_CHANNEL` | 선택. 승인 카드를 올릴 방의 id. 있으면 `approval` 앱의 토큰도 있어야 시작한다. 비면 카드를 올리지 못한다 |
| `PUBLISHER_NOTICE_CHANNEL` | 선택. [예산 알림](docs/design/tasks/rt-publish.md#예산-알림)을 올릴 방의 id. 있으면 `notify` 앱의 토큰도 있어야 시작한다. 비면 알림을 올리지 않는다 |
| `PUBLISHER_ONTOLOGY_URL` | 선택. [방의 공개 범위](docs/design/tasks/rt-publish.md#방의-공개-범위)를 묻고 [제안의 결정](docs/design/tasks/rt-task-workflow.md#결정을-기다림)을 읽는 온톨로지 주소. `https`만 받고 루프백 주소만 `http` 허용. 승인 카드의 요청자도 여기서 확인한다. 비면 근거가 있는 답을 방에 올리지 않고 요청자에게만 보내며, 승인 카드를 올리지 못하고 제안을 낸 실행은 실패한다 |
| `PUBLISHER_ONTOLOGY_KEY_FILE` | 온톨로지의 `bot-runtime` 호출자 키 파일(16진 64자). 주소가 있으면 필수 |
| `PUBLISHER_ONTOLOGY_CA_FILE` | 온톨로지 인증서를 확인할 CA(PEM). 비면 시스템 인증서 |
| `PUBLISHER_ONTOLOGY_PUBLISHER_KEY_FILE` | 선택. 온톨로지의 `publisher` 호출자 키 파일(16진 64자). 승인된 리뷰의 [결과](docs/design/tasks/rt-publish.md#온톨로지의-execution)를 남길 때 쓴다. 있으면 `PUBLISHER_ONTOLOGY_URL`, `PUBLISHER_ONTOLOGY_KEY_FILE`, `PUBLISHER_BUILD_ID`가 필수. 비면 남기지 않는다 |
| `PUBLISHER_BUILD_ID` | 게시기 이미지를 만든 커밋. 온톨로지의 `executor_version`에 남는다 |
| `PUBLISHER_METRICS_ADDRESS` | 선택. [SDK 지표](docs/design/tasks/rt-queues.md#큐-대기-시간)를 `/metrics`로 낼 주소. 기본 `0.0.0.0:9090`. 열지 못하면 시작하지 않는다 |
| `EGRESS_ALLOW` | `slack.com,api.github.com,hooks.slack.com`이 있어야 시작한다 |
| `HTTPS_PROXY`, `NO_PROXY` | 관문과 같음 |

- 멈추라는 신호를 받으면 보내던 게시를 1분까지 끝내고 기록한다. 보내던 알림도 1분까지 기다린다
- 표의 변수가 비면 시작하지 않는다. `PUBLISHER_APPROVAL_CHANNEL`, `PUBLISHER_NOTICE_CHANNEL`, `PUBLISHER_ONTOLOGY_*`, `PUBLISHER_BUILD_ID`, `PUBLISHER_METRICS_ADDRESS`, `HTTPS_PROXY`, `NO_PROXY`는 선택이고, `TEMPORAL_TLS_*`는 모두 비우면 평문이다
- 결과를 알 수 없는 게시는 다시 보내지 않는다. 남은 행을 찾고 정리하는 방법은 [계약](docs/design/tasks/rt-publish.md#한-번만-올리기)에 있다

## 고정 사례 평가

```sh
go run ./cmd/boteval -bots <정의 디렉터리들의 상위 디렉터리> -max-tokens <토큰 상한>
```

- 선언형 정의마다 `eval/cases.yaml`의 입력과 기대 조건으로 통과·실패를 낸다. 형식과 다시 녹화하는 절차는 [고정 사례 평가](docs/eval.md)
- PR은 바뀐 정의만 녹화 응답으로 평가한다. 프롬프트, 스킬, 추론 강도, 모델 ID, 도구가 바뀌면 설정 해시가 달라져 다시 녹화할 때까지 실패한다
- 모델 키 `EVAL_MODEL_API_KEY`는 예약 실행과 수동 실행의 `live` job만 받는다. 같은 저장소의 PR과 포크 PR 모두 키 없이 실행된다

## 도구·액션 등록부

`lint`가 정의의 `tools`와 `actions`를 바이너리에 내장한 등록부와 대조한다. 다른 등록부를 넘기는 인자는 없다.

| 규칙 | 거부하는 것 |
|---|---|
| `unknown_tool` | `registry/tools.yaml`에 없는 도구 |
| `write_tool` | `read_only: true`가 아닌 도구 |
| `unknown_action` | `registry/actions.json`에 없는 액션 유형 |
| `action_proposer` | ontology 액션 정의의 `proposers.bots`에 없는 봇의 제안 |

- `registry/tools.yaml`은 손으로 고친다. 도구마다 제공처로 `bot_guard_path`(프록시의 GET 경로)나 `ontology_query`(저장된 질의 이름, 검색은 `search`) 하나를 적는다
- `registry/actions.json`은 생성물이다. `ai-workkit/ontology` main의 커밋 하나를 고정해 만들고, CI가 그 커밋에서 다시 만든 결과와 비교한다
- 액션 정의가 바뀌면 새 커밋으로 다시 만든다
  - `registry.yml`이 매일 고정 커밋과 ontology main의 `actions/`를 비교해 다르면 실패한다. PR의 `check`는 막지 않는다. 60일 동안 저장소에 활동이 없으면 GitHub이 예약 실행을 끈다
  - `pin` job과 그 단계에는 `continue-on-error`와 `if`를, job에는 `needs`도 값과 관계없이 쓰지 않는다. 고정 커밋이 뒤처져도 job이 성공으로 표시되거나 실행되지 않아 알림이 빠질 수 있어 `registry`의 테스트가 거부한다
  - `parseActions`는 빈 id와 중복 id를 거부한다

```sh
git clone https://github.com/ai-workkit/ontology <ontology 경로>
go run ./registry/genactions "$(git -C <ontology 경로> rev-parse HEAD)" <ontology 경로>/actions > registry/actions.json
```

## 권한 경계

원칙: 모델(LLM)을 부르는 프로세스는 게시·변경 토큰을 갖지 않는다. 한 프로세스가 신뢰할 수 없는 입력, 모델 키, 쓰기 토큰 셋을 함께 갖지 않는다.

| 프로세스 | 모델 | 갖는 비밀값·토큰 | 들어오는 신뢰할 수 없는 입력 |
|---|---|---|---|
| 관문 `gateway` | 없음 | Slack 앱 수준 토큰(`connections:write`), GitHub·Jira 웹훅 비밀값, inbox 쓰기 DB 계정 `bot_gateway`(버튼 결과 `button_reply`에 넣기, 게시기가 부탁한 승인 문서 `approval_document`를 채우기, 지난 파티션과 중복 키를 지우는 정리 함수 실행 포함), 승인 게이트의 `runtime` 호출 키(버튼 전달, 승인 문서 읽기) | 웹훅·이벤트 원문(서명 검증 전까지) |
| 디스패처 `dispatcher` | 없음 | inbox 읽기 DB 계정 `bot_dispatcher`, Temporal 인증서 `bot-dispatcher`(워크플로 시작·취소·목록·실행 이력 읽기, 예약 만들기·고치기·지우기), Temporal 코덱 키, 워크로드 토큰 서명 키(제안에 쓰고, `DISPATCHER_QUERY_TOKENS`를 켜면 봇의 `query` 토큰도 발급), 큰 이벤트 본문의 객체 저장소 쓰기·지우기 계정과 그 표(`claim_object`)의 DB 권한 | inbox 이벤트 본문(라우팅 키만 읽음), 처리기가 낸 제안(정의의 `actions`와 대조한 뒤 온톨로지로만 보냄), 워커가 질의 토큰을 부탁하며 낸 공개 키 |
| 공용 워커 `worker` | 있음 | 모델 API 키, bot-guard 프록시 주소(읽기 전용 도구), Slack 읽기 토큰 파일(`channels:history`, `groups:history`, `channels:read`, `groups:read`. 워커가 띄운 프록시가 읽음. 아직 연결하지 않음), 예산 DB 계정 `bot_worker`, Temporal 인증서 `bot-worker`와 코덱 키, 큰 이벤트 본문의 객체 저장소 읽기 계정. 온톨로지 질의를 켰으면 도는 실행의 `query` 토큰(정의에 적힌 질의만, 실행의 시간 상한에 만료. [계약](docs/design/tasks/rt-querytoken.md))과 도는 실행에 그 토큰을 부탁할 Temporal 권한(Workflow Update) | 이벤트 본문, 도구 결과, 모델 출력, Slack 스레드 답글의 작성자와 시각 |
| 에이전트 워커 `worker`(`agent` 큐) | 샌드박스 안에서만 부름 | 예산 DB 계정 `bot_worker`, Temporal 인증서 `bot-worker`와 코덱 키, 런처에 넘길 모델 자격 증명(`AGENT_PASS_ENV`), 큰 이벤트 본문의 객체 저장소 읽기 계정 | CLI 출력 |
| 워크플로 워커 `worker`(`WORKER_MODE=workflow`) | 없음 | 예산 DB 계정 `bot_worker`, Temporal 인증서 `bot-worker`와 코덱 키. 모델 키나 게시 토큰이 있으면 시작하지 않음 | 이벤트 본문, 활동의 결과 |
| 기록 워커 `worker`(`record` 큐) | 없음 | Temporal 인증서 `bot-worker`와 코덱 키 | 실행 기록 |
| 샌드박스 안 에이전트 | 있음 | 모델 자격 증명만(bot-guard 런처가 나머지 환경 변수 제거) | 이벤트 본문, 저장소 코드, 웹 페이지, 읽기 전용 도구의 결과 |
| 게시기 `outbox` | 없음 | Slack 봇 토큰(`chat:write`, 답을 올리는 앱은 `channels:read`·`groups:read`·`users:read`·`im:write`), GitHub 댓글·리뷰 토큰, 게시 기록 DB 계정 `bot_publisher`(inbox 읽기 포함), Temporal 인증서 `bot-worker`와 코덱 키, 온톨로지 room-check·제안 상태 읽기 호출 키, 온톨로지 `publisher` 호출 키(승인된 리뷰의 실행 결과 기록) | 워커 출력 `output.v1`(검사 통과분만 게시), 승인 카드(다시 만든 것과 같을 때만), 워커가 남긴 예산 알림 행(봇 id와 이유만), 관문이 넘긴 버튼 결과와 `response_url`(Slack 주소만), 관문이 채운 승인 문서(서명 검증 전까지) |
| 전용 워커(화면 QA). 코드는 ui-qa 저장소, 아직 배포하지 않음 | 없음 | Temporal 코덱 키, 자기 자리의 임대만 늘리는 DB 계정 `bot_external_worker`(`slot_renew` 하나, 표 권한 없음) | 이벤트 본문, 웹 페이지 |
| 예산 API `budget-api` | 없음 | 예산 DB 계정 `bot_budget_api` | GitHub Actions의 OIDC 토큰(서명 검증 전까지), 봇이 보낸 실행 id와 모델 이름, 토큰 수 |
| 온톨로지 수집기 `collector`. 코드는 ontology 저장소, 아직 배포하지 않음 | 없음 | inbox 읽기 DB 계정 `bot_ontology_collector`(모든 출처의 이벤트 본문을 읽고 `ontology` 커서만 옮김). 출처를 읽는 키와 온톨로지 DB 계정은 [ontology](https://github.com/ai-workkit/ontology/blob/main/docs/design/image.md#명령과-db-역할)가 정함 | inbox 이벤트 본문(객체 ID만 뽑음), 출처 API의 응답 |
| 코덱 서버 `codec-server` | 없음 | Temporal 코덱 키 | Web UI·CLI가 보낸 페이로드(토큰 검증 전까지) |
| 일일 대사 `reconcile-expect -check` | 없음 | DB 계정 `bot_dispatcher`(읽기만 함), Temporal 인증서와 코덱 키, Langfuse 프로젝트 키 | Langfuse의 trace |
| bot-approval | 없음 | 승인 서명 키, 승인 상태 DB 계정 `bot_approval`, 호출자(`ontology`, `runtime`) 확인 키, 온톨로지 제안·역할 읽기 키 | 제안, 버튼 콜백 |
| bot-guard 실행기 | 없음 | 저장소·권한을 좁힌 변경 토큰, 온톨로지 `guard` 호출 키(실행 결과 기록) | 승인 문서(서명 검증 전까지) |

- 관문의 `runtime` 키가 새면 게이트에 등록된 아무 사용자의 승인 클릭을 꾸며 보낼 수 있다. 게이트의 역할과 인원 확인은 클릭에 적힌 사용자를 볼 뿐이라 막지 못한다. 관문 말고는 주지 않는다
- DB 계정의 표와 함수 권한은 [권한 표](docs/design/db-roles.md), Temporal 인증서의 권한은 [bot-deploy](https://github.com/ai-workkit/bot-deploy/blob/main/docs/design/tasks/dp-tp-authz.md#권한-표)에 있다
- 게시 대상은 원래 이벤트의 방·스레드·PR로만 정한다. 워커 출력이 대상을 바꿀 수 없다
- 정의의 `actions`에 없는 동작은 런타임이 bot-approval로 보내지 않는다
- 이 표를 바꾸는 변경은 만들지 않은 다른 세션이 끝까지 다시 읽고 저장소 소유자가 허락한 뒤에 병합한다

## 경계 프로토콜

| 경계 | 형식 | 바꿀 수 있는 것 |
|---|---|---|
| 관문 → 디스패처 | Postgres `inbox` 행, `event.v1` | 관문 언어(ADR-0001 다시 볼 조건 1) |
| 디스패처 → 워커 | Temporal 작업 큐, `task.v1` JSON | 워커 언어(ui-qa는 TypeScript) |
| 워커 → 게시기 | `output.v1` JSON | 게시기 구현 |
| 워커, 디스패처 → 온톨로지 API | `wltoken.v1` JWT | 검증 구현. `testdata/wltoken/vectors.json`과 같은 판정을 냄. 정규형이 아닌 base64url 조각과 중복 claim은 거부([지킬 것](docs/design/tasks/rt-wltoken.md#ontology가-지킬-것)) |
| 워커 → 승인·실행 | `ProposedAction` → 디스패처 → 온톨로지 제안 API, 승인 문서 v2, bot-guard CLI·stdio | 없음(ontology `action_type.v1`과 승인 문서 v2를 따름) |

- 필드 추가만 하위 호환이다. 삭제·의미 변경은 스키마 버전을 올린다
- Go 타입을 경계 너머로 공유하지 않는다. 다른 언어 구현은 JSON Schema만 보고 짠다
- `task.v1`과 `output.v1`의 필드 뜻, 호환 규칙, 다른 언어 워커가 받을 파일은 [작업 메시지 계약](docs/design/tasks/rt-task.md)에 있다

## 다른 저장소와 연결

- `bot-record`: `record.Run`, `record.ProposedAction`, `otelrecord`를 import한다. 정의 목록에서 `reconcile` 기대 목록을 만든다
- `ontology`: 제안은 온톨로지 제안 API로 내고, 읽기 도구는 저장된 질의를 부른다. 액션 유형 목록의 원본
- `bot-approval`: 접수된 제안의 카드를 승인 방에 올린다. 승인과 실행의 결과는 워크플로가 온톨로지에서 읽는다
- `bot-deploy`: 이 저장소 서비스 차트를 사내·로컬에 같은 값 구조로 배포한다
- `bot-guard`: 에이전트 실행은 `bot-guard run`, 도구 호출은 읽기 전용 프록시를 쓴다
- 봇 저장소(review-bot, deploy-check, ui-qa, ops-board, work-bot): 정의 파일과 처리기만 갖는다. 옮기는 이슈 목록은 이관 문서에 있다

## 검증

```sh
gofmt -l .
go vet ./...
golangci-lint run ./...
go test -race ./...
(cd bench/dispatcher/rust && cargo test)
(cd tools/ajvcases && npm ci --ignore-scripts && node --test && node check.mjs ../../task/testdata)
golangci-lint run --build-tags integration ./...
make itest
```

## 이미지와 차트

```sh
sh scripts/build-image.sh arm64 --load -t bot-runtime:dev # 이 기기의 아키텍처로
tests/chart.sh # 렌더링 검사. helm과 yq가 필요함
internal/testenv/run.sh "$PWD/tests/image.sh" # 이미지로 역할마다 프로세스를 띄움. Docker가 필요함
```

- 이미지 하나에 실행 파일, `bots/`, `migrations/`가 들어 있다. 역할은 차트가 정하고, 파드에는 그 역할의 비밀값만 붙는다([표](docs/design/tasks/rt-image.md#차트))
- `image.yml`은 PR과 `main`에서 만들어 검사만 한다. 발행은 `main`에서 직접 실행할 때만 하고 다이제스트를 작업 요약에 적는다
- 워커를 새 이미지로 올릴 때는 앞 태그를 `worker.previousTags`에 남긴다([순서](docs/design/tasks/rt-image.md#워커의-교체))

## 마이그레이션 번호

- PR의 `migration-number`가 실행 시점의 기준 브랜치 최신 커밋과 PR을 병합한 결과에서 `migrations/`의 번호 중복을 찾는다. 겹치면 PR의 파일 번호를 올린다
- 기준 브랜치와 충돌하는 PR도 실패한다. 충돌을 풀어 push하면 다시 대조한다
- `main`의 `migrations/`가 바뀌면 `migrations-rerun.yml`이 열린 PR의 `migration-number`를 다시 실행한다. 다시 실행한 결과가 나오기 전에는 이전 결과가 남아 있으므로 바로 이어서 병합하지 않는다
- 다시 실행하지 못한 PR이 있으면 `migrations-rerun`이 실패하고 PR 번호를 적는다. GitHub은 처음 실행한 지 30일이 지난 실행을 다시 돌리지 않는다. 그 PR은 새 커밋을 push하거나 닫았다가 다시 연다

## DB 역할

- 관문, 디스패처, 워커, 게시기, 예산 API, 전용 워커, 온톨로지 수집기는 `bot_gateway`, `bot_dispatcher`, `bot_worker`, `bot_publisher`, `bot_budget_api`, `bot_external_worker`, `bot_ontology_collector`로 접속한다. 표와 열, 함수의 권한은 이 저장소의 마이그레이션이 준다([권한 표](docs/design/db-roles.md))
- 역할은 bot-deploy가 만든다. 역할이 없는 DB에는 마이그레이션이 적용되지 않는다
- 로컬에서 `migrations/`를 직접 적용할 때는 superuser로 일곱 역할을 먼저 만든다. `make itest`와 CI는 스스로 만든다

```sh
for role in bot_gateway bot_dispatcher bot_worker bot_publisher bot_budget_api bot_external_worker bot_ontology_collector; do psql -d postgres -c "CREATE ROLE $role"; done
```

## 통합 테스트

```sh
git clone https://github.com/ai-workkit/bot-runtime && cd bot-runtime
make itest
```

- 준비물: Go 1.27, C 컴파일러(`-race`), Docker, `make`, `openssl`
- `make itest`가 Postgres 18.7, Temporal 개발 서버(서버 1.33.0), SeaweedFS 4.23 컨테이너를 띄우고 `go test -tags integration ./...`를 실행한 뒤 지운다. 포트는 `127.0.0.1`에 자동 배정한다. CI의 `integration.yml`도 같은 명령을 쓴다
- 이미지와 마이그레이션 도구의 버전은 [`internal/testenv/run.sh`](internal/testenv/run.sh)에 고정한다. bot-deploy의 `versions.yaml`이 바뀌면 함께 올린다
- 서버가 없거나 건너뛴 테스트가 하나라도 있으면 실패한다
- 통합 테스트 파일은 첫 줄에 `//go:build integration`을 적고 아래 함수로 서버를 받는다

| 함수 | 주는 것 |
|---|---|
| `testenv.Postgres(t, "../migrations")` | 새 DB의 접속 URL. bot-deploy의 마이그레이션 도구가 그 폴더의 SQL을 적용한 상태. 역할은 DB 소유자이고 superuser가 아님 |
| `testenv.As(t, db, "bot_worker")` | `db`에 서비스 역할로 접속하는 URL. 역할과 비밀번호는 `run.sh`가 만듦 |
| `testenv.Temporal(t)` | 새 네임스페이스에 연결한 Temporal 클라이언트 |
| `testenv.TemporalOptions(t)` | 새 네임스페이스를 등록하고 서버 주소와 이름을 채운 `client.Options`. `codec`의 `Dial`에 넘기거나 한 네임스페이스에 여러 번 연결할 때 쓴다 |
| `testenv.S3(t)` | 새 버킷의 이름과 S3 접속 정보 |

- `inbox/` 테스트는 역할과 DB 설정을 만들 superuser가 필요해 `postgres:18` 컨테이너를 직접 띄우고 끝나면 지운다. `go test -race -tags integration ./inbox/...`만으로도 돌고 Docker가 없으면 실패한다
- `run.sh`에 명령을 넘기면 서버를 띄운 채 그 명령을 실행한다. `claim/` 테스트가 이 방법을 써서 `go test -race -tags integration ./claim/...`만으로도 돈다
- 워크플로 단위 테스트는 서버 없이 Temporal Go SDK의 `testsuite`로 쓴다. 타이머를 기다리지 않고 시간을 건너뛴다. 예시는 [`internal/testenv/testenv_test.go`](internal/testenv/testenv_test.go)의 `TestWorkflowSkipsTime`

## 확인한 것과 못 한 것

- 확인: 클라이언트 인증서를 요구하는 시험용 gRPC 서버에서 올바른 인증서의 접속, 인증서 없음·다른 CA·다른 서버 이름의 거부, 인증서 파일을 바꾼 뒤의 새 접속
- 못 함: 실제 Temporal frontend(bot-deploy)에 mTLS로 접속
- 확인: 골격에서 `gofmt -l .`(출력 없음), `go vet ./...`, `golangci-lint run ./...`(0 issues, v2.15.0), `go test -race ./...` 통과. Go 1.27.4, macOS 로컬
- 확인: Go·Rust 최소 디스패처 스파이크 3회씩(ADR-0001 표). 맥 한 대 결과
- 확인: `go test -race ./...`에서 `botdef.Parse`와 예시 3개 검사 통과. `additionalProperties: false`, `budget` 필수, 트리거 개수 제한을 하나씩 빼면 테스트가 실패
- 확인: `schema/bot.v1.json`의 `required` 항목을 하나씩 빼면 `botdef` 테스트가 실패(`if` 조건과, 바깥 `trigger`가 같은 필드를 요구하는 트리거별 `source`는 빼고). 따옴표 없는 날짜를 자리와 함께 거부
- 확인: `botdef lint examples/bots`가 정의 3개 통과. 의미 검사 규칙마다 통과·실패 테스트
- 확인: 등록부 대조 규칙 네 개의 통과·실패 테스트. `botdef lint ./bots`가 정의 5개 통과
- 못 함: `registry/tools.yaml`의 경로가 bot-guard 프록시 허용 목록에 있는지 CI에서 대조. 지금 두 경로는 bot-guard의 [허용 목록 예시](https://github.com/ai-workkit/bot-guard/blob/main/testdata/proxy/github.toml)에 있음
- 못 함: `config.*` 이름이 실제 설정에 있는지, 이벤트 이름 오타 확인. 스키마와 `botdef lint` 모두 형식만 봄
- 확인: `botdiff`의 상향 항목, 승인 조건, CODEOWNERS 대조를 하나씩 빼면 테스트가 실패
- 확인: `.github/CODEOWNERS`에서 Go 패키지 줄 22개를 하나씩 지우면 테스트가 실패
- 확인: `bots/runtime.yaml`의 두 값 비교와 승인 확인을 하나씩 빼면 테스트가 실패
- 확인: PR이 `tools/botdiff`나 `botdef`를 고쳐도 상향이면 `approval` 스크립트가 실패(테스트가 임시 저장소에서 실행)
- 확인: 다른 base로 통과한 상향 PR의 base를 `main`으로 바꾸면 `approval`이 실패(테스트 PR의 Actions 실행)
- 못 함: 두 사람이 승인한 상향 PR의 통과, 브랜치 보호에서 병합이 막히는지. 조직 구성원이 한 명이고 브랜치 보호가 꺼져 있음
- 못 함: actionlint
- 확인: `inbox` 통합 테스트가 GitHub Actions의 `postgres:18` 컨테이너에서 통과. 고유 제약, 본문 상한, 읽기 대기, 파티션 함수의 조건을 하나씩 빼면 테스트가 실패
- 확인: CI의 `migrations` job에서 bot-deploy 마이그레이션 도구로 `migrations/` 적용
- 확인: 기준 브랜치에 같은 번호가 있으면 `migration-number` 스크립트가 실패하고 번호를 올리면 통과. 기준 브랜치 받기, 번호 비교, 충돌 거부를 하나씩 빼면 테스트가 실패(테스트가 임시 저장소에서 실행)
- 못 함: `main`에 push한 뒤 열린 PR의 `migration-number`가 다시 실행되는지. 스크립트는 테스트의 가짜 `gh`와 로컬에서 실제 GitHub API로 한 번 실행함
- 확인: 커서 역행 거부, 읽은 상한과 저장된 가장 큰 `id`를 넘는 커서 거부, 느린 커서가 막는 파티션 삭제, 30일 경계, 삭제 전 잠금을 하나씩 빼면 테스트가 실패
- 확인: 관문이 시작할 때와 주기마다 `inbox`를 정리하고, 실패와 막힌 파티션을 로그로 냄. 정리가 멈춰도 수신과 종료가 됨. 주기 호출, 시간 제한, 로그를 하나씩 빼면 테스트가 실패. 실제 Postgres에서는 주기를 50ms로 줄여 실행
- 못 함: 경보 로그를 담당자에게 보내는 연결
- 확인: 관문의 서명 비교, 저장소 허용 목록, 저장 뒤 응답을 하나씩 빼면 테스트가 실패. 실제 Postgres에서 재전송이 한 행이고 DB가 멈추면 503
- 확인: Jira 수신의 서명 비교, 프로젝트 허용 목록, 408과 503 응답, 재시도 기록을 하나씩 빼면 테스트가 실패. 실제 Postgres에서 재시도가 한 행이고, 식별 헤더가 없으면 본문 해시로 중복을 가림
- 못 함: 실제 Jira 웹훅 수신과 재시도. 이벤트 종류별 본문에 프로젝트 키가 있는지
- 못 함: 실제 GitHub 웹훅과 `ping` 수신, 실제 전송 기록의 재생, 경계 프록시를 거친 수신
- 확인: 가짜 Socket Mode 서버에서 저장 전 ack 금지, 2초 기한, 토큰과 `ticket`의 로그 노출, 연결 교체를 하나씩 깨면 테스트가 실패. 실제 Postgres에서 재전송이 한 행이고 DB가 멈추면 ack하지 않음
- 확인: 가짜 Socket Mode 서버에서 모르는 버튼 거부, 승인 게이트의 거부·실패·시간 초과 때 ack 금지를 하나씩 빼면 테스트가 실패. 실제 Postgres에서 승인 버튼은 inbox에 남지 않고 기록 버튼은 다시 와도 한 행
- 확인: 승인 버튼의 결과를 관문 역할로 넣고 게시기 역할로 읽어 한 번만 보내고 지움. 게시기는 `hooks.slack.com`에만 연결. 주소 검사와 권한을 하나씩 빼면 테스트가 실패
- 못 함: 실제 Slack 앱에서 버튼을 눌렀을 때의 오류 표시와 재전송(ai-workkit/bot-runtime#6), 실제 `response_url`에 보낸 글
- 확인: ops-board의 예약 실행이 알림 카드 하나를 방에 올리고, inbox에 두 번 넣은 같은 버튼이 작업과 표 하나가 됨. 실제 Postgres와 Temporal, 가짜 Slack과 Prometheus
- 못 함: 봇의 글에 투표 버튼 붙이기, 운영 워커에서 ops-board 실행(ai-workkit/bot-runtime#39)
- 못 함: 실제 Slack 앱의 Socket Mode 연결, 재전송, 연결 갱신. Slack 앱이 없음(ai-workkit/bot-runtime#6)
- 확인: 수신 span에 본문·토큰 없음, 결과의 합과 받은 수와 span 수의 일치, 내보내기가 멈췄을 때의 응답. 관련 코드를 하나씩 빼면 테스트가 실패. 실제 Postgres와 가짜 OTLP 수신기에서 bot-record `reconcile`의 불일치 0건
- 못 함: 실제 Collector와 Langfuse로 보낸 관문 span의 대사, 하루 한 번 돌리는 대사 프로세스
- 확인: 예제 봇 3종과 `pr-size`의 실행이 `record.Run`으로 남고 `reconcile-expect -check`의 불일치 0건. 정의를 바꾼 뒤의 실행은 새 `bot.version`으로 남고 두 버전의 커밋을 찾음. 실제 Postgres와 Temporal, 가짜 모델과 Langfuse, 가짜 Slack과 GitHub. `task.v1` 워크플로로 실행
- 확인: 꺼진 `bots/work-bot` 정의의 사본을 켜서, inbox에 넣은 멘션이 답 하나로 게시되고 `record.Run`으로 남음. 실제 Postgres와 Temporal, 가짜 Slack과 온톨로지
- 확인: work-bot 처리기가 코드 질문을 에이전트에 맡기고 답을 카드로 냄. 답과 분류기는 고정값. 에이전트가 적은 근거는 쓰지 않아 문장이 모두 「못 한 것」에 적힘
- 못 함: 사내 워크스페이스의 질문에 work-bot이 답하기(ai-workkit/bot-runtime#37)
- 확인: 기록 검사 실패를 실행 실패로 돌리는 조건과 기대 목록의 정의 대조를 하나씩 빼면 테스트가 실패
- 못 함: 운영 실행의 기록. 워크플로 워커의 배포가 없음. bot-deploy 스모크에서 확인 이미지 실행, 실제 Langfuse로 보낸 봇 실행의 대사
- 못 함: PgBouncer를 거친 넣기와 읽기, 동기 복제 지연이 읽기 대기에 주는 영향. 관문 부하 테스트 이슈에서 잰다
- 확인: 고정 사례 평가의 판정 조건, 토큰 예산, 설정 해시, 워크플로의 키 분리를 하나씩 빼면 테스트가 실패
- 확인: 같은 정의의 평가 해시와 `record.Run`의 `bot.config_hash`가 같음. 속성 기록을 빼면 테스트가 실패
- 못 함: 운영 실행의 `bot.config_hash` 기록. 워크플로 워커의 배포가 없음
- 못 함: 실제 모델로 평가. `anthropic` 구현을 등록했고 키로 부르지는 않음. 예시 정의의 녹화 응답은 손으로 쓴 것
- 못 함: 평가 예약 실행. `eval.yml`이 main에 있어야 실행됨
- 못 함: Postgres·Temporal을 붙인 관문 지연. 관문 부하 테스트 이슈에서 잰다
- 못 함: `check`를 `if: false`로 둔 PR을 GitHub에서 올려 `itest` 실패 확인. 같은 테스트를 워크플로 사본으로 로컬에서 확인
- 확인: GitHub Actions `ubuntu-latest`(amd64)에서 저장소를 받아 `make itest` 하나로 통합 테스트 통과. 건너뛴 테스트 없음
- 확인: 서버가 없을 때의 실패와 건너뛴 테스트 검사를 빼면 `internal/testenv` 테스트가 실패
- 확인: macOS(arm64)에서 `make itest` 통과. 한 번 실행
- 확인: 스파이크 부하 도구를 한 기계(macOS)에서 Go·Rust 서버에 붙여 동작 확인. 측정값으로 쓰지 않음
- 확인: 부하 도구가 응답 전에 끊긴 연결과 본문 중간에 끊긴 응답을 실패로 셈. 성공으로 세게 바꾸면 테스트가 실패
- 확인: 외부 글 표시가 `event.v1`에서 `task.v1`, `output.v1`까지 이어지고, 그 실행의 쓰기 제안을 승인 없이 실행하면 거부. `task/`의 안전장치를 하나씩 빼면 테스트가 실패
- 확인: `task/testdata/cases.json`의 `approval`을 뺀 사례를 `ci.yml`의 `check`가 Ajv 8.20.0(Node 24)으로 판정해 기대값과 비교. 기대값을 하나씩 뒤집으면 `tools/ajvcases`가 실패
- 확인: 워크로드 토큰의 만료, 대상, `alg` 고정, 다른 봇 거부, 사슬 확인을 하나씩 빼면 테스트가 실패. 봇이 부른 실행의 토큰과 `record.Run`의 사슬이 같음
- 확인: `testdata/wltoken/vectors.json` 75개를 Node 22의 jose 6.3.1과 Ajv 8.20.0으로 실행한 판정이 Go와 같음. jose만으로는 다름. 세 조각의 base64url 정규형 확인을 빼면 6개, 중복 claim 확인을 빼면 3개가 `ok`로 바뀜. 저장소 밖에서 한 번 실행했고 CI에는 없음
- 확인: OpenSSL 3.6.5와 LibreSSL 3.3.6으로 [키 만들기](docs/design/tasks/rt-wltoken.md#키) 명령을 실행한 키를 읽음
- 확인: 디스패처가 Temporal 실행 기록에서 이벤트, 이어진 실행, 예약 실행의 작업을 읽어 토큰을 만들고 가짜 제안 API에 냄. 암호화한 실제 Temporal 이력에서 실행. 정의에 없는 액션, 거부, 응답 없음, 카드 대조의 안전장치를 하나씩 빼면 테스트가 실패
- 못 함: 실제 온톨로지 API와 승인 게이트로 제안 제출
- 확인: Go와 TypeScript SDK가 쓴 `testdata/external` 벡터를 Go가 읽음. 코덱의 추가 인증 데이터를 바꾸거나 벡터의 게시 대상, 출처, 기록 속성을 고치면 테스트가 실패
- 확인: 저장소 밖 시제품으로 TypeScript 워커가 Temporal 개발 서버에서 `task.v1`을 받아 `output.v1`과 `record.Run`을 돌려줌. 임대 갱신, 자리 상실, 재시도, 시간 상한 포함
- 못 함: ui-qa 저장소의 실제 TypeScript 워커와 대사(ai-workkit/bot-runtime#40)
- 확인: 활동, 로컬 활동, 자식, 신호, 업데이트, 메모, 요약, Continue-As-New를 쓰는 워크플로의 히스토리를 코덱 없이 읽으면 검색 속성 말고는 모두 암호문
- 확인: 키 교체를 거친 실행이 이어서 끝나고 그 히스토리가 재생됨. `codec/`과 `cmd/codec-server/`의 안전장치를 하나씩 빼면 테스트가 실패
- 확인: 예산 API가 가짜 발급자의 토큰에서 발급자, 대상, 만료, 저장소, 워크플로가 하나라도 다르면 거부하고, 실제 Postgres에서 상한을 넘은 실행과 호출을 거부. 확인을 하나씩 빼면 테스트가 실패
- 못 함: 실제 GitHub Actions 토큰으로 예산 API 호출. review-bot의 연결과 배포가 없음(#41)
- 못 함: 사내 IdP의 토큰, 실제 Web UI와 CLI를 붙인 복호화(ai-workkit/bot-deploy#35)
- 확인: ui-qa의 TypeScript 구현이 `testdata/codec/vectors.json`의 사본을 그 저장소의 CI에서 실행함(ai-workkit/bot-runtime#40)
- 확인: 테스트용 프록시를 거친 HTTP/2 요청, 리디렉션, WebSocket 업그레이드. `netout/`의 안전장치를 하나씩 빼면 테스트가 실패
- 확인: bot-deploy의 egress 프록시(Envoy v1.40.2 컨테이너)를 거친 요청 성공, 목록 밖 404, 없는 호스트 503, 프록시 중단의 분류. macOS에서 한 번 실행했고 CI에는 없음
- 못 함: `netout.proxy.failures` 수집. OpenTelemetry 지표인데 내보내는 설정을 켠 역할이 없어 `/metrics`에도 나오지 않고, bot-deploy의 Collector는 trace만 받음
- 확인: 가짜 CLI로 에이전트 활동의 정상, 시간 초과, 비정상 종료. 런처 확인, 시간 초과 뒤 프로세스 그룹 종료, 메모리 상한을 하나씩 빼면 테스트가 실패
- 확인: 가짜 CLI와 도구 프록시로 에이전트에 `bot-guard mcp`를 넘기고, 프록시의 도구가 정의와 다르거나 도구 서버가 붙지 않은 실행을 거부함. 실행 전체를 예약하고 CLI의 사용량으로 정산하는 것은 실제 Postgres와 Temporal에서도 실행. 비교, 거부, 예약, 정산을 하나씩 빼면 테스트가 실패
- 확인: 가짜 CLI로 처리기가 에이전트에 일을 맡기고 형식을 갖춘 답을 받음. 정의에 `agent`가 없는 처리기, 형식에 어긋난 답, 다시 불려 다른 일을 맡긴 처리기는 실패. 실제 Temporal 개발 서버에서 두 큐를 오가는 실행, 취소, 이력 재생도 실행
- 못 함: 실제 CLI의 답 형식 옵션(`--json-schema`, `--output-schema`). 문서로만 확인했고 도구와 함께 쓸 때의 출력은 문서에도 없음
- 확인: 워커의 환경 변수와 토큰 파일에 둔 워크로드 토큰이 에이전트 CLI의 환경 변수, 인자, 표준 입력에 없음
- 확인: macOS에서 bot-guard 866be85, srt 0.0.84, Claude Code 2.1.357을 가짜 모델 API에 붙여 활동이 답을 받음. 저장소 밖에서 한 번 실행했고 CI에는 없음
- 못 함: 실제 모델 계정으로 에이전트 실행, 실제 CLI가 샌드박스 안에서 도구를 부르는 것과 알려 주는 사용량, Codex의 정상 응답, Linux의 실제 샌드박스 안 실행
- 확인: 정의 300개 라우팅 표. 봇 글, 꺼진 정의, 정의에 없는 방, 이전 정의 유지의 조건을 하나씩 빼면 테스트가 실패
- 확인: Postgres 18.7에서 `dispatcher preview`가 커서 뒤의 이벤트만 나누고 커서를 그대로 둠
- 확인: 연결 풀 4개에서 동시에 시작한 1,000건이 봇별·전체 상한을 지킴. Temporal 워커 프로세스를 SIGKILL로 죽이면 임대가 끝난 뒤 기다리던 실행이 자리를 받음. 상한, 회수, 갱신, 반납의 조건을 하나씩 빼면 테스트가 실패
- 못 함: 실제 봇 실행에서의 동시 실행 상한. 워크플로 워커의 배포가 없고 에이전트 활동은 자리를 받지 않음. 임대 60초와 대기 간격은 측정값이 아님
- 확인: 하루 실행 수·비용과 실행당 상한의 직전·직후, UTC 하루 경계, 동시에 부른 호출, 사용량이 없는 응답, 급증 차단. 실제 Postgres와 가짜 모델에서 실행. 안전장치를 하나씩 빼면 테스트가 실패
- 못 함: 실제 모델 응답의 사용량으로 정산(ai-workkit/bot-runtime#25), Actions에서 도는 봇의 API 호출(ai-workkit/bot-runtime#41). 급증 배수와 단계 수 기본값은 정해진 운영 값이 없음
- 확인: 다른 프로세스에서 건 차단 뒤 새 실행 0건, 예약 실행과 예산 확인에서의 차단, 진행 중 실행 취소, 하루 비용 상한 뒤 다음 UTC 자정까지의 멈춤. 실제 Postgres와 Temporal에서 실행. 안전장치를 하나씩 빼면 테스트가 실패
- 못 함: 권한 회수를 bot-guard가 실행하는 쓰기에 적용하는 일. 게시기는 게시 직전에, 디스패처는 정책 승인 액션을 제안하기 직전에 확인함
- 확인: 서명한 GitHub 웹훅이 관문, inbox, 라우팅, Temporal을 거쳐 예제 처리기의 `output.v1`로 나옴. `cmd/worker` 테스트는 활동만 부르는 테스트용 워크플로를 씀
- 확인: 처리기의 패닉이 다시 시도되지 않고 실행 실패로 이력에 남음. 등록 확인, 패닉 처리, 시간 상한, 출력 대조를 하나씩 빼면 테스트가 실패
- 확인: 처리기의 제안을 내고 승인 카드를 올린 뒤 제안 ID, 승인 상태, 거부 코드를 실행 기록에 남김. 거부, 거절, 만료는 실패로 끝남. SDK의 테스트 환경에서 실행. 안전장치를 하나씩 빼면 테스트가 실패
- 확인: 제안의 승인, 거절, 만료, 실행 결과를 가짜 온톨로지에서 읽어 실행된 제안만 성공으로 끝냄. 실제 Temporal에서 세 번 읽어도 이력은 활동 하나이고, 기다리지 않던 코드의 이력도 재생됨. 안전장치를 하나씩 빼면 테스트가 실패
- 확인: 정책으로 승인된 리뷰가 가짜 승인 게이트, 관문의 채우기, `approval_document`를 거쳐 가짜 GitHub에 한 번 올라감. 실제 Postgres(관문과 게시기의 역할)와 Temporal, 같은 서명 라이브러리로 만든 문서. 승인 문서는 실행 이력에 없음. 안전장치를 하나씩 빼면 테스트가 실패
- 못 함: 실제 온톨로지에서 결정을 읽는 일, 실제 승인 게이트에서 승인 문서를 읽는 일. 처리기, 디스패처, 게시기, 관문을 모두 프로세스로 띄운 제안 실행
- 확인: inbox에 넣은 이벤트가 디스패처, `task.v1` 워크플로, 처리기를 거쳐 가짜 GitHub에 한 번 게시됨. 성공, 활동 실패, 취소, 게시 중 취소마다 실행 기록이 하나. 실제 Postgres와 Temporal. 서버에서 받은 이력 넷을 재생함
- 못 함: 전용 워커의 활동을 `task.v1`로 부른 실제 서버 실행. 선언형과 에이전트는 `tests/e2e`의 가짜 모델과 런처로만 실행. 서버에서 일어난 Continue-As-New, mTLS 서버와 운영 DB 역할로 띄운 워크플로 워커
- 확인: 가짜 Slack과 GitHub 서버, 실제 Postgres에서 출력과 승인된 리뷰를 한 번만 게시. 올린 리뷰의 id를 실행 기록의 `bot.external_ref`에 남김. 서명 없는 승인 문서, 다른 방과 PR, 비밀값, 허용 도메인 밖 링크의 검사를 하나씩 빼면 테스트가 실패
- 확인: 가짜 Slack 서버에서 승인 카드를 승인 방에 한 번만 올리고, 카드의 글이나 버튼이 제안의 내용과 다르거나 요청자가 온톨로지의 제안과 다르면 올리지 않음. 검사를 하나씩 빼면 테스트가 실패
- 확인: 실제 Postgres에서 워커 역할이 남긴 예산 초과를 게시기 역할로 읽어 가짜 Slack에 한 번 올림. 속도 제한에 걸린 알림은 다시 보냄. 권한과 검사를 하나씩 빼면 테스트가 실패
- 확인: 가짜 Slack과 온톨로지에서 방의 모두가 볼 수 있음, 일부만 볼 수 있음, 무응답의 세 경우. 방에 올리는 것은 첫째뿐이고 나머지는 요청자의 개인 메시지와 방의 한 줄. 검사를 하나씩 빼면 테스트가 실패
- 확인: 도구가 돌려준 객체를 다 모았다고 알 수 없는 답은 온톨로지가 모두 볼 수 있다고 답해도 방에 올라가지 않음. 도구를 부르지 않은 답은 방에 올라감. `kind`, 정의의 도구, 출처, 결과의 형식을 보는 코드를 하나씩 빼면 테스트가 실패
- 못 함: 실제 GitHub 응답에서 읽은 객체 id가 온톨로지의 id와 같은지. 실제 온톨로지 API와 Slack 워크스페이스로 방의 공개 범위 확인
- 못 함: 실제 승인 게이트가 돌려준 카드로 게시
- 못 함: 실제 Slack 앱과 GitHub 토큰으로 게시, 실제 속도 제한 응답, bot-approval이 발급한 문서로 게시
- 확인: 올린 리뷰의 id를 가짜 온톨로지에 실행 결과로 남김. 남기지 못하면 리뷰를 다시 올리지 않고 결과만 다시 보내고, 끝내 못 남기면 실패로 끝남. 안전장치를 하나씩 빼면 테스트가 실패
- 확인: 서명을 확인한 뒤 올리지 않은 리뷰를 가짜 온톨로지에 실패로 남기고, 남긴 뒤에는 거부한 까닭이 없어져도 올리지 않음. 막는 행은 실제 Postgres에서도 확인. 안전장치를 하나씩 빼면 테스트가 실패
- 못 함: 실제 온톨로지에 실행 결과를 남기는 일. 온톨로지가 `post_review_comment` 제안을 아직 접수하지 않음
- 확인: 한 작업 큐를 상한까지 채워도 다른 큐의 대기 시간이 그대로이고, 새 버전을 배포해도 시작한 실행은 이전 버전의 워커가 끝냄. 모르는 큐 이름 거부, 동시 활동 상한, 버전 고정을 하나씩 빼면 테스트가 실패
- 확인: 워커가 큐 이름으로 에이전트와 처리기 활동 중 하나를 고르고, 처리기 정의가 쓰지 않는 큐면 시작하지 않음
- 확인: 고정 응답 모델로 GitHub 이벤트가 도구 호출을 거쳐 `output.v1`로 나옴. 실제 Temporal 이력을 재생해도 모델 호출 수가 그대로이고 자리를 반납함
- 확인: 정의에 없는 도구 거부, 도구 호출 횟수 상한, `customer` 자료의 외부 모델 거부, 압축 뒤의 금지 규칙, 토큰 상한을 하나씩 빼면 테스트가 실패
- 확인: macOS에서 bot-guard 1ef5fa5의 프록시를 유닉스 소켓과 `127.0.0.1`로 띄워 도구 목록, 정상·잘린 본문, 거부를 받음. 상류는 가짜 서버. 저장소 밖에서 한 번 실행했고 CI에는 없음
- 확인: 선언형 활동이 모델 요청마다 하루·실행당 상한을 예약하고 사용량으로 정산함. 하루 비용 상한에 닿은 봇의 다음 요청은 모델에 닿지 않음. 실제 Postgres와 Temporal, 가짜 모델에서 실행. 예약, 다시 보낼 때의 새 예약, 처리되지 않은 요청만 0으로 하는 정산, SDK 재시도 끄기를 하나씩 빼면 테스트가 실패
- 못 함: 실제 모델 호출. 추론 블록 되돌려 보내기, 캐시, 거절의 실제 응답은 SDK에 넣은 가짜 스트림으로만 봄
- 확인: 정의에 적은 온톨로지 질의만 가짜 온톨로지에 닿고, 토큰이 모델 요청, 결과와 오류, 로그, 프록시의 인자와 환경 변수에 없으며, 실행이 끝나면 토큰 파일과 프록시가 없어짐. 가짜 온톨로지는 실제 검증기로 토큰을 봄. 도구 거르기, 빈 환경 변수, 지우기를 하나씩 빼면 테스트가 실패. macOS에서 bot-guard 721d0b8의 프록시로도 같은 테스트를 한 번 실행했고(`BOT_GUARD=<실행 파일의 절대 경로>`) CI는 가짜 프록시를 씀
- 확인: 온톨로지 검색(`ontology_search`)이 가짜 온톨로지에 POST로 나가고 찾은 객체가 근거가 됨. 정의에 없으면 나가지 않음. 응답의 모양을 모르면 근거를 적지 않고 까닭을 로그에 남김. macOS에서 bot-guard 841130c의 프록시로도 같은 테스트를 한 번 실행함
- 확인: 디스패처의 활동이 실제 Temporal 실행 기록을 읽어 질의 토큰을 주고, 그 토큰으로 질의가 가짜 온톨로지에 닿음. Payload Codec이 없어도 이력에 토큰과 경로가 없고, 다시 시도한 활동의 토큰도 같은 때에 끝나며, 취소하거나 워커가 `SIGKILL`로 죽은 뒤 토큰 파일이 지워짐. 실행 대조, 감싸기, 만료, 지우기의 안전장치를 하나씩 빼면 테스트가 실패
- 못 함: 운영 워커에서 온톨로지 질의 실행. 워커가 Workflow Update를 보낼 Temporal 권한과 워커 이미지의 bot-guard가 없음. 에이전트 워커는 질의를 쓰는 정의로 시작하지 않음. 실제 온톨로지 API의 응답도 확인하지 못함
- 확인: 처리기와 에이전트 워커 프로세스가 빌드 id를 가진 배포 버전으로 폴링하고, 현재 버전으로 정한 뒤 활동을 실행하고, 큐 대기 시간을 `/metrics`에 냄. 버전 설정과 지표 연결을 하나씩 빼면 테스트가 실패
- 못 함: `record` 큐 워커의 버전 고정. 큐마다 나눈 배포와 현재 버전 바꾸기, 운영 Prometheus의 워커 지표 수집
- 확인: 실제 Temporal 개발 서버에서 디스패처와 게시기의 `/metrics`에 SDK 지표가 나오고, 멈추라는 신호를 받아도 하던 활동의 결과를 보냄. 에이전트와 선언형 활동의 취소 대기, 두 워커의 종료 대기 시간을 하나씩 빼면 테스트가 실패
- 못 함: 운영 Prometheus의 디스패처·게시기 지표 수집. bot-deploy의 수집 대상 설정이 필요함
- 확인: 실제 Postgres와 Temporal 개발 서버에서 디스패처 프로세스를 봇에 나누는 도중과 커서를 옮기기 전에 `SIGKILL`로 죽였다 살려도 작업마다 실행이 한 번. 중복 거부 정책과 커서 순서를 하나씩 빼면 테스트가 실패
- 확인: 실제 Postgres와 Temporal 개발 서버에서 `dispatcher run` 프로세스가 이벤트를 워크플로로 시작하고 예약을 등록함. 예약 실행이 작업을 받고, 차단한 봇은 이벤트와 예약 모두 실행되지 않음. 연결을 하나씩 빼면 테스트가 실패
- 확인: `dispatcher run` 프로세스가 시작한 실행을 `task.v1` 워커 프로세스가 끝냄([장애 주입 테스트](tests/chaos/README.md))
- 못 함: 배포 매니페스트로 띄우는 일
- 못 함: 실제 Slack·GitHub·Jira 본문으로 봇 글 판단
- 확인: Temporal 1.33.0에서 정의의 추가·변경·삭제가 Schedule에 반영되고 다른 주체의 Schedule은 그대로임. 안전장치를 하나씩 빼면 테스트가 실패
- 확인: 서버를 4분 멈췄을 때 `skip`과 `run_once`의 동작. macOS에서 한 번 실행했고 CI에는 없음
- 확인: SeaweedFS 4.23과 Temporal 1.33.0에서 1MB 도구 출력을 다룬 실행의 히스토리가 16KiB 이하이고 객체는 암호문. 해시·크기 대조, 버킷 확인, 활동 밖 호출 거부, 보관 기간의 조건을 하나씩 빼면 테스트가 실패
- 못 함: 실제 30일 보관 기간이 지난 뒤의 객체 정리. 테스트는 실행을 지우고 확인 시각을 당김. SeaweedFS가 아닌 S3 호환 저장소, `https` 주소
- 확인: 128KiB를 넘는 이벤트로 시작한 실행의 히스토리에 참조만 남고, 디스패처의 DB 권한만으로 객체를 쓰고 지움(PostgreSQL 18.7, Temporal 개발 서버, 서명을 확인하는 가짜 S3)
- 못 함: 전용 작업 큐 워커의 128KiB를 넘는 이벤트. 거절하고 로그에 남김
- 확인: 시간 건너뛰기 환경에서 이벤트 2만 건을 넘는 실행이, 실제 Temporal에서 1만 건을 넘는 실행이 Continue-As-New로 이어지고 신호와 업데이트를 한 번씩 처리함. 기준, 처리기 대기, 취소 확인을 하나씩 빼면 테스트가 실패
- 못 함: 실제 봇의 긴 실행
- 못 함: Linux 두 대 재측정([표](docs/measurements/dispatcher-linux.md) 비어 있음), ssh 너머 서버 실행
- 확인: 관문, 디스패처, 게시기, 워커의 통합 테스트가 프로세스마다 자기 DB 역할로 접속해 통과. 준 권한을 하나씩 거두면 권한 표 비교와 동작 테스트가 실패
- 못 함: bot-deploy가 만든 역할과 PgBouncer를 거친 접속. 차트(`charts/bot-runtime/`)를 bot-deploy에 아직 더하지 않음
- 확인: 설정 저장소의 push 세 건이 배포 확인의 통과, 실패, 시간 초과로 기록됨. 실제 Postgres와 Temporal, 가짜 Job 실행기
- 못 함: 실제 Kubernetes Job과 승격 제안(ai-workkit/bot-runtime#38)

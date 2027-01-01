# DB 역할과 권한

프로세스마다 자기 로그인 역할로 접속하고 코드가 실제로 쓰는 권한만 받음. 이슈 #154.

## 경계

| 내용 | 맡는 곳 |
|---|---|
| 로그인 역할, 비밀번호, 접속과 스키마 `USAGE` | bot-deploy([역할](https://github.com/ai-workkit/bot-deploy/blob/main/docs/design/roles.md)) |
| 표, 열, 함수의 `GRANT` | 이 저장소의 `migrations/` |

- 역할이 없으면 마이그레이션이 실패함. 건너뛰면 권한 없이 배포되고 서비스가 뜬 뒤에야 드러남
- 배포 순서는 역할이 든 차트를 먼저, 이 마이그레이션이 든 `migrate` 이미지를 다음에
- 로컬과 CI는 마이그레이션 전에 역할을 만듦. `internal/testenv/run.sh`, `ci.yml`의 `migrations` job, `inbox/postgres_test.go`

## 프로세스별 권한

`UPDATE`와 괄호가 있는 권한은 열 단위. `-check`는 `reconcile-expect -check`

| 표 | `bot_gateway` | `bot_dispatcher` | `bot_worker` | `bot_publisher` | `bot_budget_api` | `bot_ontology_collector` |
|---|---|---|---|---|---|---|
| `inbox` | `INSERT` | `SELECT` | | `SELECT` | | `SELECT` |
| `inbox_dedupe` | `SELECT`, `INSERT` | | | | | |
| `inbox_cursor` | | `SELECT`, `UPDATE (last_id)` | | | | `SELECT`, `UPDATE (last_id)`. `ontology` 행만 |
| `inbox_duplicate` | `SELECT`, `INSERT`, `UPDATE (count)` | | | | | |
| `gateway_receipt` | `SELECT`, `INSERT`, `UPDATE (count)` | `SELECT`(`-check`) | | | | |
| `slot` | | | `SELECT`, `INSERT`, `UPDATE (running, expires_at)`, `DELETE` | | | |
| `budget_day` | | | `SELECT`, `INSERT`, `UPDATE (bot_id, runs, tokens, cost_nano)` | | `SELECT`, `INSERT`, `UPDATE (bot_id, runs, tokens, cost_nano)` | |
| `budget_run` | | | `SELECT`, `INSERT`, `UPDATE (day)` | | `SELECT`, `INSERT`, `UPDATE (day)` | |
| `budget_call` | | | `SELECT`, `INSERT`, `UPDATE (tokens, cost_nano, settled)` | | `SELECT`, `INSERT`, `UPDATE (tokens, cost_nano, settled)` | |
| `budget_notice` | | | `INSERT` | `SELECT`, `UPDATE (sent_at)` | `INSERT` | |
| `button_reply` | `INSERT` | | | `SELECT`, `DELETE` | | |
| `approval_document` | `SELECT (proposal_id, requested_at, answered_at)`, `UPDATE (answered_at, envelope, code)` | | | `SELECT`, `INSERT (proposal_id)`, `DELETE` | | |
| `bot_block` | | `SELECT` | `SELECT`, `INSERT` | `SELECT` | `SELECT`, `INSERT` | |
| `bot_cancel` | | | | | | |
| `claim_object` | | `SELECT`, `INSERT (key, namespace, workflow_id)`, `UPDATE (history_gone, check_at)`, `DELETE` | | | | |
| `publication` | | | | `SELECT`, `INSERT`, `UPDATE (external_ref, sent_at)`, `DELETE` | | |

| 함수 | 역할 |
|---|---|
| `inbox_add_partition(date)`, `inbox_expired_partitions()`, `inbox_drop_partition(date)`, `inbox_delete_expired_keys()` | `bot_gateway` |
| `slot_renew(text, interval)` | `bot_worker`, `bot_external_worker` |

`bot_external_worker`(웹 페이지를 여는 전용 워커)는 표의 권한이 없고 이 함수 하나만 실행함

코드가 쓰는 이유가 바로 보이지 않는 권한

- `inbox_dedupe`, `inbox_duplicate`, `gateway_receipt`의 관문 `SELECT`: `ON CONFLICT`가 대상 열을 읽음
- 디스패처와 온톨로지 수집기의 `inbox` `SELECT`: 읽기와 커서 상한 트리거
- `budget_day`의 `UPDATE (bot_id)`: 하루 행을 잠그는 `ON CONFLICT DO UPDATE`
- `budget_run`의 `UPDATE (day)`: `SELECT ... FOR UPDATE`는 열 하나의 `UPDATE` 권한이 있어야 함. 코드는 값을 고치지 않음
- `budget_notice`의 게시기 `UPDATE (sent_at)`: 보낸 시각을 적고, 보내는 동안 `FOR UPDATE SKIP LOCKED`로 잠금
- `button_reply`의 게시기 `SELECT`: `DELETE ... RETURNING`과 보낼 행 찾기. 관문은 넣은 행을 다시 읽지 못함
- `approval_document`의 관문 `SELECT`: 답이 없는 부탁 찾기. `envelope`와 `code`는 읽지 못함
- `claim_object`의 디스패처 권한: 큰 이벤트 본문의 객체를 적고, 히스토리가 지워진 실행의 객체를 지움. 본문을 읽는 워커는 이 표를 보지 않음
- `slot`의 워커 권한: `slot_acquire`는 부른 역할의 권한으로 돎
- 예산 API의 `bot_block` `INSERT`: 하루 비용 상한에 닿은 봇을 멈춤. 차단을 풀지는 못함

### 온톨로지 수집기

`bot_ontology_collector`는 [ontology 저장소의 수집기](https://github.com/ai-workkit/ontology/blob/main/docs/design/collector.md)가 inbox를 읽는 계정. 이 저장소의 코드는 쓰지 않음

- 보는 것: 보관 중인 `inbox`의 모든 열과 모든 출처의 행. `body`는 출처가 보낸 JSON 그대로이고 가리거나 암호화하지 않으므로 봇이 받은 Slack 방과 개인 메시지의 글, GitHub과 Jira의 본문이 평문으로 보임. 디스패처, 게시기와 같은 범위
- 출처나 열로 좁히지 않은 이유: 수집기가 본문에서 객체 ID를 뽑음. 행 보안을 켜면 관문, 디스패처, 게시기에도 정책이 있어야 해서 기존 역할의 동작이 정책에 매임
- 커서는 `ontology` 행만 옮김. 트리거 `inbox_cursor_own`이 이 역할에만 걸리고 디스패처의 권한과 동작은 그대로임. 다른 행을 고치는 문장은 SQLSTATE `42501`. 트리거의 조건에 역할 이름이 적혀 있어 이름을 바꿀 때 함께 고침
- 막지 못하는 것: 다른 행의 읽기, `SELECT ... FOR UPDATE`로 잡는 행 잠금. 열의 `UPDATE` 권한이 있으면 잠글 수 있음

`bot_runtime`은 표와 함수의 권한이 없음. bot-deploy [bot_runtime에서 옮기기](https://github.com/ai-workkit/bot-deploy/blob/main/docs/design/roles.md#bot_runtime에서-옮기기)의 역할 표대로 접속과 `USAGE`만 둠

## 주지 않은 것

| 쓰는 코드 | 필요한 권한 | 지금 상태 |
|---|---|---|
| `dispatcher block`, `unblock`, `cancel` | `bot_block`의 `INSERT`, `UPDATE (released_by, released_at)`, `bot_cancel`의 `INSERT` | 운영자 역할이 없음. 비상 접속을 씀 |
| `budget.Daily.Clean` | `budget_run`의 `DELETE` | 부르는 프로세스가 없음 |

부르는 프로세스를 더하는 PR이 새 마이그레이션으로 권한을 주고 위 표를 옮김

## 확인

| 안전장치 | 테스트 |
|---|---|
| 역할마다 권한이 위 표와 정확히 같음. 표를 더하면 여기에 적어야 함 | `TestRoles_ExactPrivileges`(`tests/roles`) |
| 주지 않은 문장, 표 삭제, 스키마 변경, 다른 프로세스의 표 거부 | `TestRoles_Denied` |
| 관문, 디스패처의 코드가 자기 역할로 동작 | `TestRoles_Gateway`, `TestRoles_Dispatcher` |
| 온톨로지 수집기가 계약의 순서로 읽고 자기 커서만 옮김. 디스패처의 커서와 나중에 더한 소비자의 커서는 거부되고, 디스패처는 그대로 | `TestRoles_OntologyCollector` |
| 워커의 코드 | `TestRoles_Worker`(`budget`) |
| 전용 워커가 임대를 갱신하고, 표 읽기와 `slot_acquire`, `bot_block_active`는 거부됨 | `TestSlotRenew_Privileges`(`budget`) |
| 예산 API의 코드 | `TestRoles_BudgetAPI`(`budget`), `TestRun`(`cmd/budget-api`) |
| 게시기의 코드 | `TestStore`(`publish/reply`, `publish/document`), `TestOnce_OneClaims`, `TestPublishOutput_Postgres`, `TestPostNotice_Postgres`(`publish`) |
| 프로세스 실행 | `cmd/gateway`, `cmd/dispatcher`, `cmd/publisher`, `cmd/worker`, `tests/e2e`의 통합 테스트 |

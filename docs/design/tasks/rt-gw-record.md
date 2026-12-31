# 관문 수신 기록과 일일 대사

- 작업: `rt.gw-record.impl`(#13)
- 앞 계약: [웹훅 관문](rt-github.md), [Jira](rt-jira.md), [Slack Socket Mode](rt-slack-socket.md), [Slack 버튼](rt-slack-interact.md), [event.v1과 inbox](rt-inbox.md), [bot-record의 span 계약](https://github.com/ai-workkit/bot-record/blob/main/docs/design/otel-span.md)
- 코드: `gateway/telemetry/`(span과 지표), `gateway/daily/`(집계와 대사 입력), `migrations/0003_gateway_receipt.sql`, `cmd/gateway/record.go`(연결)

## 결과

요청이나 envelope 하나는 결과 하나로 끝나고, 결과의 합이 받은 수

| 결과 | 뜻 | 출처에 성공으로 답함 | 생기는 곳 |
|---|---|---|---|
| `stored` | 저장 | 함 | 모두 |
| `duplicate` | 이미 받은 중복 키 | 함 | 모두 |
| `rejected_signature` | 서명이 없거나 틀림(401) | 안 함 | GitHub, Jira |
| `rejected_size` | 본문이 2MiB 초과 | Slack만 함. 웹훅은 413 | 모두 |
| `error` | 저장 실패와 기한 초과(503), 읽지 못한 본문(400, 408), 처리하지 않는 envelope, ack하지 않은 버튼 | 안 함 | 모두 |
| `rejected_body` | `jsonb`가 거부한 본문 | 함 | 모두 |
| `forwarded` | 승인 버튼을 승인 게이트에 넘겼고 게이트가 반영했다고 답함. inbox에는 없음 | 함 | Slack |
| `ignored` | 허용 목록 밖, `ping` | 함 | GitHub, Jira |

- 이슈의 다섯에 `rejected_body`, `forwarded`, `ignored`를 더함. `rejected_body`는 inbox가 이미 쓰는 상태이고, 허용 목록에서 버린 수의 집계는 [Jira 계약](rt-jira.md#남는-위험)이 이 작업에 맡김. 둘을 `error`에 넣으면 설정대로 버린 요청이 실패로 보임
- `forwarded`를 따로 둔 이유: `stored`에 넣으면 inbox의 행 수와 어긋나고, `ignored`에 넣으면 처리한 승인이 버린 요청으로 보임
- 기록 버튼의 결과는 다른 이벤트처럼 `Put`의 결과. 모르는 버튼, 게이트의 거부와 실패는 ack하지 않으므로 `error`. 까닭은 관문 로그에 남음
- `ignored`를 받은 수에서 빼지 않음. span이 있으므로 빼면 대사가 어긋남
- 세지 않는 것: 관문에 없는 경로와 메서드(404, 405), 연결 관리용 Slack 메시지(`hello`, `disconnect`), 프레임 상한 8MiB를 넘어 연결이 끊긴 메시지

## span

| 항목 | 값 |
|---|---|
| 이름 | `gateway.receive <출처>` |
| 종류, 부모 | Server, 없음. 요청 헤더의 `traceparent`는 쓰지 않음 |
| 시작, 끝 | 받은 시각, 응답이나 ack를 쓴 시각. Slack은 저장할 자리를 기다린 시간도 포함 |
| 상태 | `error`면 Error. 오류 문구는 넣지 않음 |

- 자리를 기다리는 Slack envelope은 연결마다 하나. 그 뒤에 온 envelope은 관문이 앞의 것에 자리를 준 다음 연결에서 꺼내므로, 꺼낸 때가 받은 시각. 그전에 밀린 시간은 span에 나오지 않음

| 속성 | 값 | 있는 때 |
|---|---|---|
| `bot.gateway.source` | `slack`, `github`, `jira` | 항상 |
| `bot.gateway.result` | 위 결과 | 항상 |
| `bot.latency_ms` | 시작부터 끝까지 | 항상 |
| `bot.gateway.app` | Slack 앱 id | 저장을 시도한 Slack 이벤트와 기록 버튼, 승인 버튼 |
| `bot.gateway.type` | `event.v1`의 `type`. 버튼은 `block_actions.<action_id>` | 저장을 시도한 이벤트와 기록 버튼, 승인 버튼 |
| `bot.event_id` | 중복 키. 기록 버튼은 `sha256:<중복 키의 SHA-256>` | 저장을 시도한 이벤트와 기록 버튼 |
| `langfuse.trace.name` | `gateway-<출처>` | 항상. 대사의 trace 수를 세는 이름 |

- `bot.event_id`와 `bot.latency_ms`는 bot-record의 `schema/bot-record.yaml`에 있는 이름. `bot.gateway.*`는 없는 이름이고 접두사와 타입 규칙만 따름
- 봇 실행이 아니라서 `bot.id` 같은 필수 속성은 넣지 않고 `record.Run`으로 만들지 않음. 저장하기 전에 span id가 있어야 해서 끝난 실행을 받는 `otelrecord.Emit`도 쓸 수 없음
- 본문, 비밀값, 서명, 저장소·조직 이름, 사용자 ID, 오류 문구는 넣지 않음. 앱, 종류, 중복 키는 이름 형식(공백과 한글이 없는 정해진 글자)일 때만 넣고 아니면 속성을 뺌
- 기록 버튼의 중복 키에는 누른 사람의 `user.id`가 들어 있어 해시만 넣음. 같은 클릭은 해시도 같고, inbox 행과는 `traceparent`로 이어짐. 사용자 ID 목록과 누른 시각을 아는 쪽은 해시를 맞춰 볼 수 있음
- 모르는 버튼과 필요한 값이 빈 버튼의 span에는 앱과 종류를 넣지 않음
- span의 `traceparent`를 `event.v1`에 넣음. 디스패처가 작업에 그대로 이어 줌([라우팅](rt-route.md)). 승인 게이트의 버튼 API에는 `traceparent`를 받는 자리가 없어 승인 버튼은 넘기지 않음

### 응답을 막지 않음

- `otelrecord.NewProvider`는 대기열이 차면 `End`가 기다림. 관문은 응답한 뒤 크기 2048의 대기열에 넣고 고루틴 하나가 끝냄
- 대기열이 차면 span을 버리고 경고 로그를 냄. 수는 남으므로 그날 대사가 불일치로 드러냄

## 집계

- 결과마다 메모리에서 세고 10초마다, 그리고 종료할 때 `gateway_receipt(day, source, result, process, count)`에 저장
- 요청마다 DB에 쓰지 않는 이유: 서명을 확인하지 못한 요청이 DB에 쓰면 안 됨([inbox 계약](rt-inbox.md#본문-상한은-2mib)). DB가 멈춘 동안의 `error`도 DB가 돌아온 뒤 저장됨
- `process`는 관문 프로세스가 시작할 때 만든 무작위 값. 프로세스마다 누적값을 덮어쓰므로 커밋 여부를 모르는 저장을 다시 해도 두 번 더해지지 않음
- `day`는 받은 시각의 UTC 날짜. span의 시작 시각과 같아 대사의 하루 경계가 맞음
- 프로세스가 강제 종료되면 마지막 저장 뒤의 수(최대 10초)를 잃음. 내보내지 못한 span도 함께 사라짐
- `inbox_duplicate`는 읽지 않음. 저장 기한을 넘긴 뒤 커밋된 중복은 span에서 `error`라 두 수가 다를 수 있음

출처별 하루 수신·중복·거절 수

```sql
SELECT source, sum(count) AS received,
       coalesce(sum(count) FILTER (WHERE result = 'duplicate'), 0) AS duplicate,
       coalesce(sum(count) FILTER (WHERE result LIKE 'rejected%'), 0) AS rejected
  FROM gateway_receipt WHERE day = :day GROUP BY source;
```

## 지표

`GATEWAY_METRICS_ADDRESS`의 `/metrics`에 Prometheus 형식으로 냄. 이름, 이름표, 구간은 대시보드와 경보가 읽으므로 바꾸면 bot-deploy도 바꿔야 함

| 이름 | 종류 | 이름표 | 뜻 |
|---|---|---|---|
| `bot_gateway_received_total` | counter | `source`, `result` | 받아서 끝낸 요청과 envelope 수. `result`는 [결과](#결과)의 값 |
| `bot_gateway_ack_seconds` | histogram | `source` | 받은 때부터 성공으로 답할 때까지의 시간. 시작과 끝은 span과 같은 시각 |

- `source`는 `slack`, `github`, `jira`. 봇은 관문이 아니라 디스패처가 정하므로 봇 이름표가 없음. Slack 앱, 사용자, 채널, 저장소는 넣지 않음
- 시계열은 처음부터 0으로 냄. 없다가 1로 생기면 Prometheus의 `increase`가 그 한 건을 놓침
- ack 시간에는 출처에 성공으로 답한 것만 넣음. `error`, `rejected_signature`, 웹훅의 `rejected_size`는 빠짐. 저장하지 않고 끝나는 거절을 섞으면 p99가 실제보다 짧게 보임. 기한을 넘긴 저장도 `error`라 빠지므로 p99는 `error` 수와 함께 봄
- 구간(초): 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3, 5, 10. 3은 Slack, 10은 GitHub이 응답을 기다리는 시간. 나머지는 측정값이 아닌 설계 값
- 프로세스마다 0부터 셈. 하루 수는 `gateway_receipt`를 씀
- 주소를 비우면 열지 않음. 열지 못하면 관문이 시작하지 않음

| 볼 것 | 식 |
|---|---|
| 출처별 수신 | `sum by (source) (rate(bot_gateway_received_total[5m]))` |
| 중복 | `sum by (source) (rate(bot_gateway_received_total{result="duplicate"}[5m]))` |
| 거절 | `sum by (source, result) (rate(bot_gateway_received_total{result=~"rejected_.*"}[5m]))` |
| ack p99 | `histogram_quantile(0.99, sum by (source, le) (rate(bot_gateway_ack_seconds_bucket[5m])))` |

### GC 지표

관문, 디스패처, 워커, 게시기가 자기 `/metrics`에 함께 냄(`internal/gcmetrics`). [ADR-0001](../../decisions/0001-언어-선택.md)의 다시 볼 조건 2(GC가 요청 p99에 보임)를 판정할 때 씀

| 이름 | 종류 | 뜻 |
|---|---|---|
| `go_sched_pauses_total_gc_seconds` | histogram | GC가 프로세스를 멈춘 시간 |
| `go_cpu_classes_gc_total_cpu_seconds_total` | counter | GC가 쓴 CPU 시간의 추정치 |
| `go_cpu_classes_total_cpu_seconds_total` | counter | 프로세스가 쓸 수 있던 CPU 시간(`GOMAXPROCS` × 지난 시간)의 추정치 |

- 이름표가 없음. 프로세스 하나에 시계열 12개
- 다른 Go 런타임 지표는 내지 않음. `NewGoCollector`가 옵션과 관계없이 내는 goroutine 수 등은 따로 뺌
- 멈춤의 구간 경계는 `client_golang`이 정하고 약 11배씩 벌어짐(0.08ms, 0.9ms, 10ms, 117ms). p99는 자릿수만 봄
- CPU 시간 둘은 서로 나눌 때만 씀. 나눈 값은 실제로 쓴 CPU가 아니라 쓸 수 있던 CPU에서 GC가 차지한 비율

## 대사

- `daily.Calls`가 bot-record `reconcile.CallCounter`. 출처마다 받은 수를 `gateway-<출처>`로 돌려줌
- 상대는 같은 이름의 루트 trace 수(`reconcile.LangfuseTraces`). 받은 것마다 trace가 하나
- 기대 목록에 넣을 이름: `gateway-slack`, `gateway-github`, `gateway-jira`. 빠지면 대사가 `unknown`으로 알림
- 저장된 수가 하나도 없는 날은 오류. 조용한 날과 관문이 세지 못한 날을 가를 수 없음. bot-record의 호출 기록 파일과 같은 규칙

## 설정과 권한

- `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`: 필수. `/v1/traces`까지 적은 주소. 평문 `http`는 루프백만 됨. 형식이 틀리면 시작하지 않음
- `LANGFUSE_TRACING_ENVIRONMENT`: 선택. [기록 워커와 같은 이름](rt-record.md#langfuse의-환경-이름)
- 관문은 시작할 때 빈 저장으로 표와 권한을 확인하고, 실패하면 시작하지 않음
- 저장용 DB 연결은 프로세스마다 하나를 따로 씀

| 역할 | 권한 |
|---|---|
| 관문 | `gateway_receipt`의 `SELECT`, `INSERT`, `UPDATE (count)` |
| 대사를 돌리는 역할 | `gateway_receipt`의 `SELECT` |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 본문·토큰을 span에 넣지 않음 | `TestSpan_NoBodyOrToken` |
| 결과의 합 = 받은 수 = span 수(버튼 포함) | `TestReceipts_SumEqualsReceived`, `TestRun_RecordsReconcile` |
| span 이름, 속성, 시각, `traceparent` | `TestSpan_GoldenAttributes`, `TestReceipt_IncludesSlotWait` |
| 내보내기가 멈춰도 응답을 막지 않음 | `TestEnd_DoesNotWaitForExport` |
| 종료할 때 쌓인 span을 모두 끝낸 뒤 provider를 멈춤 | `TestRecordsClose_EndsQueuedSpans` |
| 다시 저장해도 늘거나 줄지 않음 | `TestFlush_KeepsCountsUntilStored`, `TestFlush_NeverDecreases`, `TestCalls_ReconcileInput` |
| UTC 하루 경계 | `TestFlush_DayBoundary`, `TestReceipt_CountsOnReceivedDay`, `TestCalls_ReconcileInput` |
| 코드와 표의 결과 목록 일치 | `TestResults_MatchMigration` |
| 대사 불일치와 빈 날 | `TestCalls_ReconcileInput` |
| 지표의 이름, 이름표, 구간 | `TestMetrics_Names` |
| 결과마다 하나로 세고, 성공으로 답한 것만 ack 시간에 넣음 | `TestMetrics_CountsResultsAndAcks` |
| 지표 주소를 열지 못하면 시작하지 않음 | `TestServeMetrics` |
| GC 지표는 고른 셋만 내고 GC마다 멈춤을 셈 | `TestNew`(`internal/gcmetrics`) |
| 관문 프로세스가 내는 지표의 전부 | `TestRun_Metrics` |
| 표가 없으면 시작하지 않음 | `TestRun_RequiresReceiptTable` |

- `TestRun_RecordsReconcile`, `TestRun_RequiresReceiptTable`, `TestRun_Metrics`, `TestCalls_ReconcileInput`, `TestFlush_NeverDecreases`는 실제 Postgres를 쓰고 `make itest`가 실행

## 남은 것

- 하루 한 번 대사를 돌리는 프로세스의 배포. 기대 목록과 대사 명령은 [실행 기록](rt-record.md#대사)에 있음
- Slack 재연결 횟수는 로그에만 있음
- 지표를 모으는 설정과 대시보드. bot-deploy의 Prometheus가 관문의 포트를 읽어야 함
- 지난 `gateway_receipt` 행의 삭제. 관문 프로세스 하나가 하루에 만드는 행은 많아야 24개

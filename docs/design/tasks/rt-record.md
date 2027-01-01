# 실행 기록과 봇 실행의 대사

- 작업: `rt.record.impl`(#30)
- 앞 계약: [작업 메시지 task.v1과 output.v1](rt-task.md), [관문 수신 기록과 일일 대사](rt-gw-record.md), [Go 처리기](rt-handler.md), [선언형](rt-decl.md), [에이전트](rt-agent.md), [전용 워커](rt-uiqa.md)
- 코드: `runrecord/`(기록), `runrecord/tally/`(기대 목록과 실행 수), `runrecord/locate/`(버전으로 커밋 찾기), `cmd/reconcile-expect/`, `cmd/worker/record.go`, `tests/e2e/`

## 범위 밖

| 항목 | 맡는 곳 |
|---|---|
| `task.v1` 워크플로. 이 문서의 `Execute`를 부르는 코드 | [task.v1 워크플로](rt-task-workflow.md) |
| 스모크 확인 이미지를 kind와 Compose에 거는 일 | bot-deploy |
| 봇마다 고유한 속성 | 각 봇의 처리기 |

## 정한 것

| 항목 | 정한 것 | 까닭 |
|---|---|---|
| 기록 단위 | 워크플로 실행 하나에 `record.Run` 하나 | 활동은 다시 시도되고, 자리를 기다리다 실패한 실행은 활동이 없음 |
| 내보내는 곳 | 전용 큐 `record`의 활동 `runrecord.write` | 처리기, 선언형, 에이전트, 다른 언어 워커의 설정을 바꾸지 않음. 워크플로 코드에서는 네트워크를 쓸 수 없음 |
| trace | 실행마다 부모 없는 루트. 관문의 trace는 `bot.event_trace_id`로 가리킴 | 관문 span 아래에 두면 trace 이름이 `gateway-<출처>`라 대사가 봇별로 세지 못함 |
| 대사의 실행 수 | Temporal의 실행 목록 | 기록 코드가 세면 기록을 부르지 않은 실행이 양쪽에서 함께 빠짐. 새 표도 필요 없음 |
| 기록 실패 | 실행 실패(`run_record`) | 이슈의 요구. 기록 없는 성공을 만들지 않음 |

## 워크플로가 부르는 방법

```go
err := runrecord.Execute(ctx, t, func(ctx workflow.Context) (jsontext.Value, error) {
	result, err := declarative.Execute(ctx, t) // 처리기, 에이전트, 전용 워커도 같음
	return result.Run, err
})
```

- 게시와 승인까지 함수 안에 넣으면 그 실패도 기록의 상태가 됨
- 함수가 돌려주는 값은 활동이 남긴 `record.Run`의 JSON. 없으면 `nil`
- 실패한 활동의 기록은 오류 details에서 찾음. 선언형은 둘째 값, 처리기는 첫 값. 첫 값이 `budget_exceeded`의 이유 같은 문자열이어도 둘째 값을 찾음
- 실패한 실행은 함수가 돌려준 기록과 오류 details의 기록을 `Merge`로 합침. 속성은 합치고 단계는 순서대로 이음. 같은 속성의 값이 다르면 `run_record`이고 원래 오류가 원인으로 남음
- 취소된 실행도 기록함. Continue-As-New로 넘어간 실행은 마지막 실행이 기록함
- 기록 활동은 30초 상한으로 다시 시도하고 1시간이 지나면 실행을 실패로 끝냄. 두 값 모두 측정값이 아님
- 기록은 함수가 끝난 뒤에 남김. 게시는 함수 안에서 끝나므로 봇의 답은 기록을 기다리지 않음
- 실행과 기록이 함께 실패하면 오류 종류는 `run_record`이고 원래 오류가 원인으로 남음

## 속성

작업에서 채우는 값. 활동이 남긴 기록에 다른 값이 있으면 실행이 실패함

| 속성 | 값 |
|---|---|
| `bot.id`, `bot.version`, `bot.trigger`, `bot.data_scope` | 작업의 같은 필드 |
| `bot.task_key` | `task_id` |
| `bot.event_id` | `event_ref.dedupe_key` |
| `bot.actor_chain`, `bot.on_behalf_of` | `ActorChain()`, `on_behalf_of`(있을 때) |
| `bot.event_trace_id` | `traceparent`의 trace id. bot-record 스키마에 없는 이름 |

활동이 남기지 않았을 때 채우는 값

| 속성 | 값 |
|---|---|
| `bot.execution_status` | `success`. 전용 워커는 `undecidable`을 낼 수 있음 |
| `bot.latency_ms` | 워크플로의 시작부터 끝까지 |
| `bot.channel_id`, `bot.thread_id`, `bot.repository` | `reply_to`의 자리 |
| `bot.pr_number` | `pull_request`로 시작하는 이벤트의 번호. 다른 이벤트의 번호는 이슈일 수 있어 넣지 않음 |

실패한 실행

| 오류 | `bot.execution_status` | `bot.error_type` |
|---|---|---|
| 종류가 `_timeout`으로 끝나는 `ApplicationError` | `timeout` | 오류 종류 |
| Temporal의 시간 초과 | `timeout` | `temporal_timeout` |
| 취소 | `failure` | `canceled` |
| 그 밖의 `ApplicationError` | `failure` | 오류 종류 |
| 그 밖 | `failure` | `unknown` |

- `bot.error_type`도 스키마에 없는 이름. 제안의 [단계](rt-task-workflow.md#결정을-기다림)에도 씀
- 시작 시각은 Temporal의 `WorkflowStartTime`. 대사가 양쪽을 같은 날로 셈
- 단계의 시각이 실행 밖이면 경계로 옮김. 워커와 Temporal 서버의 시계가 다를 수 있음

## 활동이 남기는 값

| 함수 | 쓰는 곳 |
|---|---|
| `runrecord.Set(ctx, attrs)` | 처리기가 봇 고유 속성을 더함. 이름은 `bot.`으로 시작. 원문은 넣지 않음 |
| `runrecord.Model`, `runrecord.Tool` | 선언형이 모델 호출과 도구 호출마다 단계를 더함. 토큰과 [비용](#단계의-비용)은 모델 단계에만 있음 |
| `runrecord.Agent` | 에이전트 활동이 CLI를 띄운 실행마다 모델 단계 하나를 더함 |

- 게시기는 승인된 리뷰를 올리면 `bot.external_ref`와 `bot.proposal_id`를 남김([리뷰 id의 기록](rt-publish.md#리뷰-id의-기록))
- 선언형은 `bot.config_hash`도 남김. 값은 평가와 같은 설정 해시
- 정의에 없어 거부한 도구 호출은 단계로 남기지 않음. 모델이 지어낸 이름이 들어갈 수 있음
- 취소된 활동은 결과도 details도 돌려주지 못해 단계가 남지 않음. 다시 시도한 활동은 마지막 시도의 단계만 남음

## 기록 워커

`WORKER_TASK_QUEUE=record`로 띄운 `cmd/worker`. 어느 큐의 실행이든 이 워커가 기록함

| 환경 변수 | 필수 | 뜻 |
|---|---|---|
| `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`, `TEMPORAL_CODEC_KEYRING_FILE` | 예 | 다른 워커와 같음 |
| `WORKER_TASK_QUEUE` | 예 | `record` |
| `BOTS_DIR` | 예 | `runtime.yaml`의 `internal_providers`를 읽음 |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | 예 | 기록을 보낼 전체 주소(`/v1/traces`까지) |
| `LANGFUSE_TRACING_ENVIRONMENT` | 아니요 | [Langfuse의 환경 이름](#langfuse의-환경-이름) |

- `Validate`에 걸리면 다시 시도하지 않음. `data_scope`가 `internal`이 아니면 오류에 위반 내용을 넣지 않음
- `runtime.yaml`에 없는 모델 제공자는 외부로 보고 검사함. 고객 데이터를 외부 모델에 보낸 기록은 실행 실패
- 수신기가 기록을 모두 받은 뒤에만 활동이 성공함. 받지 못하면 실패하고 다시 시도함([수신 확인](#수신-확인))
- 활동을 다시 시도해 같은 기록을 두 번 보내도 trace와 span의 id가 같음(`otelrecord`의 `StableIDs`). Langfuse가 하나로 합치고, 합치기 전에도 대사는 trace id로 세어 하나임
- 합치기 전에는 화면에 단계와 비용이 두 번 보일 수 있음([bot-record의 한계](https://github.com/ai-workkit/bot-record/blob/main/docs/design/otel-span.md#43-실행-기록-여러-건을-겹치지-않게-보내기))

### 수신 확인

활동이 span을 메모리의 대기열에 넣고 성공으로 끝나면, 그 직후 강제로 끝난 워커의 기록은 Temporal도 다시 보내지 않음

- 시도마다 `otelrecord.NewProvider`를 새로 열어 기록 하나만 보내고 `ForceFlush`로 응답을 기다림. 하나를 함께 쓰면 다른 활동의 `ForceFlush`가 이 기록까지 보내다 실패해도 그 활동만 오류를 받음
- `ForceFlush`는 그 앞에 나간 배치의 실패를 돌려주지 않음. SDK는 span 512개마다 먼저 보내고 실패를 전역 오류 처리기로만 알리므로, 그 횟수를 세어 늘었으면 실패로 봄. 정의의 `max_steps_per_run`은 10000까지 됨
- 한 요청의 기한은 OTLP 기본값 10초(`OTEL_EXPORTER_OTLP_TRACES_TIMEOUT`), 활동 하나의 상한은 30초
- 수신기는 `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`에 있는 것. Collector면 Collector가 받은 때까지만 확인하고, Collector에서 Langfuse까지는 Collector의 대기열이 맡음
- 수신기가 멈춘 동안 끝난 실행은 답을 올린 뒤에도 `Running`으로 남음. 1시간 안에 돌아오면 기록하고 끝나며, 넘으면 `run_record`로 실패함. 그동안 같은 예약의 다음 실행은 건너뜀(`Overlap: SKIP`)

### Langfuse의 환경 이름

- `LANGFUSE_TRACING_ENVIRONMENT`. Langfuse SDK가 읽는 이름과 같음. 예: `production`, `local`
- 비면 보내지 않음. Langfuse가 `default`로 저장
- 소문자, 숫자, `-`, `_` 1~40자이고 `langfuse`로 시작할 수 없음. 틀리면 시작하지 않음. Langfuse는 틀린 이름을 알리지 않고 `default`로 저장함
- 관문, 에이전트 워커, 기록 워커에 같은 값을 넣음. 게시기, 디스패처, 처리기와 선언형 워커는 span을 보내지 않아 읽지 않음
- 대사는 환경으로 거르지 않음. 시험 실행을 대사에서 빼려면 Langfuse 프로젝트를 나눔

### 단계의 비용

- 선언형의 모델 단계에 `bot.cost_usd`를 남김. [예산 정산](rt-budget.md)과 같은 단가와 사용량으로 셈. `otelrecord`가 Langfuse의 비용 칸으로 보냄
- 에이전트는 CLI를 띄운 실행마다 모델 단계 하나. 예산 장부에 넘기는 사용량을 장부의 단가(`budget.Daily.Cost`)로 셈. 이슈 [#226](https://github.com/ai-workkit/bot-runtime/issues/226)
- 실행의 합은 남기지 않음. 단계의 비용만 더하면 됨
- 실패한 요청에는 남기지 않음. 예산은 사용량을 모르면 예약한 상한만큼 쓴 것으로 세지만, 쓴 돈이 아니라 가장 큰 값임. 비용이 없는 단계는 Langfuse가 등록된 모델 단가로 셈
- 그래서 Langfuse의 하루 합은 `budget_day`보다 작을 수 있음. 다시 시도한 활동의 앞 시도와 취소된 활동의 비용도 빠짐. 상한 판단은 `budget_day`로 함

에이전트 단계와 예산 장부

| 실행 | 장부(`budget_call`) | 기록 |
|---|---|---|
| CLI가 사용량을 알려 줌. 실패한 실행도 같음 | 그 사용량 | 같은 비용과 토큰 |
| 사용량이 없거나 0, 시간·메모리 상한 | 예약한 만큼 | 단계는 있고 토큰과 비용은 비움 |
| 장부가 믿지 않는 사용량(음수, 너무 큰 수) | 예약한 만큼 | 위와 같음. 토큰만 남기면 Langfuse가 등록된 단가로 비용을 세어 장부와 달라짐 |
| CLI를 띄우지 않음(런처의 거부, 예산의 거부) | 0이거나 없음 | 단계 없음 |
| 앞 시도가 CLI를 띄우고 끝내지 못해 다시 시도함 | 앞 시도의 예약이나 정산 | 마지막 시도의 것만. 앞 시도의 비용은 빠짐 |
| 취소 | 예약한 만큼 | 단계 없음 |
| 정산하는 DB 쓰기가 실패함 | 예약한 만큼 | CLI가 알려 준 사용량의 비용 |

- 사용량이 예약을 넘은 실행도 양쪽이 같은 값을 씀. 그래서 기록이 장부보다 클 수 있는 것은 예약을 넘겨 쓰고 정산까지 실패한 실행뿐
- 모델은 정의의 첫째 것으로 적고 그 단가로 셈. CLI가 하위 에이전트에 다른 모델을 써도 장부와 같이 모두 첫째 모델로 셈
- CLI가 스스로 적는 비용(`total_cost_usd`)은 읽지 않음. 단가가 장부와 다를 수 있음
- 입력 토큰은 캐시에서 읽거나 캐시에 쓴 것을 합친 수. 선언형과 같음
- 관문의 trace에 붙는 `agent <CLI>` span에는 토큰과 비용을 적지 않음. 적으면 Langfuse가 두 번 더함
- [처리기가 맡긴 일](rt-handler.md#에이전트에-맡기기)도 같음. 처리기를 다시 부르며 처리기의 앞 기록은 버리지만 에이전트는 한 번만 돌았으므로 그 단계를 남김

## 대사

```sh
go run ./cmd/reconcile-expect -bots <정의 상위 디렉터리> [-day <YYYY-MM-DD>] [-check]
```

- 기본은 기대 목록을 bot-record `reconcile`의 JSON으로 출력. `day`는 UTC이고 비우면 어제
- 목록은 관문 셋(`gateway-slack`, `gateway-github`, `gateway-jira`)과 정의 전부. 꺼진 정의도 `min_runs` 0으로 넣음
- `min_runs`는 켜진 예약 트리거가 그날 시작할 횟수. cron은 정의 검사와 같은 해석기로, 트리거의 시간대에서 셈
- 검사에 걸린 정의가 하나라도 있으면 목록을 내지 않음
- `-check`는 관문이 받은 수와 Temporal의 실행 수를 Langfuse의 루트 trace 수와 맞춰 보고, 문제가 있으면 한 줄씩 출력하고 1로 끝남

| `-check`의 환경 변수 | 뜻 |
|---|---|
| `DATABASE_URL` | `gateway_receipt`를 읽을 접속 문자열 |
| `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`, `TEMPORAL_CODEC_KEYRING_FILE` | 실행 목록을 읽을 곳 |
| `LANGFUSE_BASE_URL`, `LANGFUSE_PUBLIC_KEY`, `LANGFUSE_SECRET_KEY` | trace를 읽을 곳. 평문 `http`는 루프백만 됨 |

- 실행 수는 그날 시작해 끝난 `task.v1`. 도는 중이거나 Continue-As-New로 넘어간 실행은 세지 않음
- 불일치로 나오는 정상 상황: 강제 종료한 실행, 작업을 만들기 전에 차단된 예약 실행, 그날 도중에 등록하거나 cron을 바꾼 예약. 기록이 없거나 `min_runs`가 지금 정의로 계산되기 때문
- 네임스페이스의 보관 기간이 지난 날은 셀 수 없음

## 버전으로 정의 찾기

```sh
go run ./cmd/botdef locate bots/<봇 id> <bot.version>
```

- 정의를 바꾼 커밋마다 `botdef.Version`을 다시 계산해 값이 같은 가장 새로운 커밋을 출력. 그 커밋의 `git show <커밋>:bots/<봇 id>/bot.yaml`이 실행한 정의
- 정의를 지운 뒤에도 찾음. 얕은 clone에서는 찾지 못할 수 있음

## 스모크 확인 이미지

`ghcr.io/ai-workkit/bot-runtime-probe`. `tests/e2e/probe`를 main에서 발행하고 태그는 `git-<커밋 앞 12자>`. 서명한 `pull_request.opened` 한 건을 관문에 보내고, Langfuse에 봇 이름의 루트 trace가 하나 늘면 0으로 끝남

| 환경 변수 | 뜻 |
|---|---|
| `PROBE_GATEWAY_URL` | 관문 주소 |
| `PROBE_GITHUB_SECRET_FILE` | 관문과 같은 GitHub 웹훅 비밀값 파일 |
| `PROBE_REPOSITORY` | 관문의 허용 목록과 봇의 필터에 있는 저장소 |
| `PROBE_BOT` | 이 이벤트를 받는 봇 id. 예제는 `pr-size` |
| `PROBE_TIMEOUT` | 기본 `2m` |
| `LANGFUSE_BASE_URL`, `LANGFUSE_PUBLIC_KEY`, `LANGFUSE_SECRET_KEY` | 기록을 읽을 곳 |

- Langfuse가 평문이면 루프백 주소로 닿아야 함. Compose는 Langfuse 컨테이너의 네트워크를 함께 쓰고 kind는 port-forward를 씀
- 늘어난 수로 판정하므로 같은 봇의 다른 실행이 없는 스택에서만 씀

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| `Validate` 실패는 실행 실패 | `TestExecute_InvalidRecordFailsRun` |
| 고객 데이터 실행의 오류에 위반 내용을 넣지 않음 | `TestExecute_InvalidRecordFailsRun` |
| 활동이 작업과 다른 값을 남기면 실행 실패 | `TestExecute_InvalidRecordFailsRun` |
| `runtime.yaml`에 있는 사내 모델은 고객 데이터에 쓸 수 있음 | `TestExecute_CustomerWithInternalModel` |
| 실패, 시간 초과, 취소된 실행도 기록 | `TestExecute_RecordsFailedRun`, `TestExecute_RecordsTemporalTimeout`, `TestExecute_RecordsCanceledRun` |
| Continue-As-New로 넘기는 실행은 기록하지 않음 | `TestExecute_ContinueAsNewIsNotRecorded` |
| 시작 시각은 Temporal의 실행 시작 | `TestExecute_StartsWithWorkflow` |
| 부모 없는 trace | `TestExecute_RecordsTaskAndSteps` |
| 같은 기록을 다시 보내도 trace 하나 | `TestRecorder_ResendKeepsOneTrace` |
| 수신기가 모두 받기 전에는 활동이 성공하지 않음. 여러 요청으로 나뉜 기록도 같음 | `TestRecorder_SucceedsOnlyWhenReceived` |
| 끝난 직후와 보내지 못하는 동안 기록 워커를 SIGKILL해도 기록은 정확히 하나 | `TestRecordWorker_KilledKeepsRecords`(`make itest`) |
| 환경 이름이 없으면 보내지 않고, 틀리면 시작하지 않음 | `TestNewProvider_Environment`(워커, 관문) |
| 모델 단계의 비용. 실패한 요청과 모르는 비용은 비움 | `TestRun_RecordsStepCost`, `TestDaily_Cost` |
| 에이전트 단계의 비용. 모르는 사용량은 비우고, 원문은 없고, `agent` span에는 적지 않음 | `TestRun_RecordsUsage`, `TestDelegate_RecordsUsage` |
| 다시 시도한 활동, 실패한 실행, 맡긴 일의 에이전트 비용을 한 번만 기록 | `TestRun_RecordsAgentCostOnce` |
| 수신기가 받은 에이전트의 비용이 예산 장부의 정산 값과 같음 | `TestRecord_ReconcilesAndFollowsDefinitionVersion` |
| 대사 기대 목록과 정의 목록 일치 | `TestExpect_MatchesDefinitions`, `TestExpect_ScheduledRuns` |
| 실행 수를 일부만 세고 넘어가지 않음 | `TestRuns_CountsEveryPage`, `TestCalls_SumsAndFailsTogether` |
| 예제 봇 3종의 대사 불일치 0건, 기록 하나가 빠지면 불일치 | `TestRecord_ReconcilesAndFollowsDefinitionVersion` |
| 정의를 바꾼 뒤의 실행이 새 버전으로 기록되고 두 버전의 커밋을 찾음 | `TestRecord_ReconcilesAndFollowsDefinitionVersion`, `TestCommit_FindsPastDefinitions`, `TestCommit_FindsRevertedDefinitionBehindMerge` |

- `TestRecord_ReconcilesAndFollowsDefinitionVersion`은 `make itest`가 실행. 관문, 기록 워커, 워크플로 워커, `reconcile-expect`, `botdef`, 확인 프로그램은 실제 실행 파일이고 Postgres와 Temporal도 실제 서버. 디스패처, 활동 워커, 게시기는 테스트 프로세스에서 돎. 모델, bot-guard, Langfuse, Slack, GitHub은 가짜
- 이 테스트의 Slack과 push 이벤트는 관문을 거치지 않고 inbox에 바로 넣음. `code-research`는 도구를 쓰는 에이전트를 아직 실행할 수 없어 `tools`를 비움. `deploy-verify`의 처리기는 테스트용

## 남은 것

- 워크플로 워커의 배포. 그때까지 운영 실행은 기록되지 않음
- bot-deploy의 kind와 Compose 스모크에 확인 이미지를 거는 일. 워크플로 워커와 게시기가 떠 있어야 함
- `-check`를 하루 한 번 부르는 프로세스의 배포

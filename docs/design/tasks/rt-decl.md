# 선언형 봇의 모델 호출과 도구 루프

- 작업: `rt.decl.impl`(#25)
- 앞 계약: [봇 정의 bot.v1](rt-def-schema.md), [작업 메시지 task.v1과 output.v1](rt-task.md), [동시 실행 상한](rt-slots.md), [하루·실행당 상한](rt-budget.md), [외부 API 클라이언트](rt-egress.md), bot-guard의 [읽기 전용 도구 프록시](https://github.com/ai-workkit/bot-guard/blob/main/docs/design/tasks/bg-16.md)
- 코드: `model/`(제공자 호출), `worker/declarative/`(활동과 도구 루프), `worker/declarative/guardproxy/`(프록시 클라이언트), `cmd/worker/`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 온톨로지 질의의 토큰을 워커에 주는 일 | 아래 「남은 것」 |
| `task.v1`을 받아 `kind`에 맞는 활동을 부르는 워크플로 | [task.v1 워크플로](rt-task-workflow.md) |
| 출력 게시 | #28 |
| `actions` 제안과 제출 | #29 |
| `record.Run` 기록 | [실행 기록](rt-record.md) |

## 워크플로가 부르는 방법

```go
result, err := declarative.Execute(ctx, t) // t는 task.Task, result는 declarative.Result
```

- `budget.WithSlot`으로 자리를 얻고 활동 `declarative.run`을 부름. 큐는 워크플로의 큐
- 활동을 부르기 전에 `budget.Begin`으로 실행을 셈. 세지 않은 실행의 모델 호출은 `budget_invalid_call`로 막힘. [task.v1 워크플로](rt-task-workflow.md)가 부름
- 워크플로를 받는 워커에 `budget.Slots`를 `Register`로 등록해 둠. 상한은 `declarative.Limits`가 정의와 `runtime.yaml`에서 읽음
- 실행 하나가 활동 하나. 모델 호출과 도구 호출은 모두 활동 안에서 하고 결과만 이력에 남음. 워크플로를 재생해도 모델을 다시 부르지 않음
- `StartToCloseTimeout`은 `budget.timeout_seconds` + 1분, 최대 5회 시도, 재시도 간격 30초 이하(자리의 임대 60초보다 짧음)

| `Result` | 값 |
|---|---|
| `output` | `output.v1`. 부른 도구마다 `body_origins`에 `tool:<이름>`, 결과의 객체는 `evidence_refs`에 들어감([근거](rt-publish.md#근거를-빠뜨린-답)) |
| `usage` | 입력·출력 토큰, 도구 호출 수, 거부한 호출 수. [하루 상한](rt-budget.md)의 정산은 모델 요청마다 활동 안에서 끝남 |
| `config_hash` | [평가](../../eval.md#설정-해시)와 같은 설정 해시 |
| `run` | [실행 기록](rt-record.md#활동이-남기는-값)에 더할 속성과 단계 |

## 실행 순서

1. `bot_id`와 `bot_version`이 시작할 때 읽은 정의와 같은지 확인하고 자리의 임대 갱신을 시작
2. `data_scope`가 `customer`인데 제공자가 `runtime.yaml`의 `internal_providers`에 없으면 모델을 부르지 않고 실패
3. 정의에 도구가 있으면 프록시의 `GET /v1/tools`에서 설명과 인자 스키마를 받음. 프록시에 없는 도구가 있으면 실패
4. 요청마다 [하루·실행당 상한](rt-budget.md)을 예약하고 모델을 부른 뒤 사용량으로 정산. 도구를 요청하면 검사한 뒤 부르고 결과를 붙여 다시 부름
5. 모델이 정상으로 끝낸 답(`end_turn`)만 `Task.NewOutput`으로 `output.v1`을 만듦

## 요청에 넣는 글

| 자리 | 내용 |
|---|---|
| `system` | 정의의 프롬프트, 정의 디렉터리의 나머지 파일(이름 순서), 실행 규칙 |
| 첫 사용자 메시지 | 이벤트 본문. 줄바꿈을 없앤 JSON 한 줄이고 출처와 함께 자료라고 적음. 예약 실행이면 예약 이름과 시각 |
| 도구 결과 | 프록시가 준 본문 그대로. 실패는 종류만 |

- `system`은 실행하는 동안 바이트까지 같음. 바뀌면 앞선 추론 블록이 거부되고 캐시도 쓰지 못함
- `temperature`, `top_p`, `top_k`는 `bot.v1`과 `model.Request`에 자리가 없음. 추론 강도는 정의의 `reasoning_effort`를 `output_config.effort`로 보냄
- 모델의 답은 받은 원문 그대로 돌려보냄. 추론 블록의 서명을 고치거나 빼지 않음

## 금지 규칙

- 규칙 글과 코드 검사가 같은 값(`rules`)에서 나옴. 허용 도구 목록과 호출 횟수 상한
- 글은 매 요청의 `system`에 들어가고 압축은 대화만 바꿈
- 코드는 도구를 부르기 직전에 검사함. 정의에 없는 이름은 프록시에 보내지 않고 거부를 결과로 돌려줌. 모델은 이어서 답할 수 있음
- 거부한 호출도 횟수에 셈. 세지 않으면 없는 도구를 되풀이해 부르는 실행이 토큰 상한까지 돎

## 상한

| 상한 | 값 | 넘었을 때 |
|---|---|---|
| 도구 호출 | 실행 하나에 20번 | 실행 실패 |
| 토큰 | `budget.max_tokens`. 입력(캐시 포함)과 출력의 합 | 다음 호출을 하지 않고 실행 실패 |
| 호출 한 번의 출력 | 32,000토큰과 남은 양 중 작은 쪽 | 잘린 답이라 실행 실패 |
| 단계·비용 | 정의의 `max_cost_per_day`, `max_cost_per_run`, `max_steps_per_run`. 모델 요청 하나가 단계 하나 | 그 요청을 보내지 않고 실행 실패(`budget_exceeded`) |
| 실행 시간 | `budget.timeout_seconds`와 `deadline`까지 남은 시간 중 짧은 쪽 | 실행 실패 |

- `budget.max_tokens`와 시간 말고는 설계 값이고 측정값이 아님
- 다음 입력은 직전 호출의 사용량에 새로 붙인 글을 2바이트당 한 토큰으로 더해 어림함. 크게 잡는 값이라 상한에 닿기 조금 전에 멈출 수 있음. 어림이 작아 상한을 넘긴 답은 버림
- 사용량을 알려 주지 않는 응답이면 상한을 지킬 수 없어 실패
- 예약하는 입력은 위의 어림값, 출력은 이번 요청의 상한. 어림이 틀린 만큼은 정산에서 고침
- 활동이 다시 시도되면 앞 시도가 쓴 토큰도 DB에 남아 있어 출력 상한이 줄어듦. 남은 출력이 1,024토큰보다 적으면 모델을 부르지 않고 `declarative_budget`

| 요청의 결과 | 정산 |
|---|---|
| 응답을 끝까지 받음 | 제공자가 알려 준 사용량. 캐시 읽기·쓰기는 따로 셈 |
| 처리되지 않은 것이 분명함: 허용 목록·아웃바운드 프록시의 거부, 408을 뺀 4xx, 529 | 0 |
| 끊긴 연결, 408, 529를 뺀 5xx, 중간에 끊긴 스트림, 취소, 사용량이 없는 응답 | 예약한 만큼 쓴 것으로 남음 |

## 압축

- 다음 입력이 100,000토큰이나 남은 토큰을 넘을 것 같으면 대화를 사용자 메시지 하나로 다시 씀
- 남기는 것: 첫 사용자 메시지, 도구 호출마다 이름·인자·결과를 담은 JSON 한 줄
- 자리가 모자라면 오래된 결과부터 뺌. 부른 사실과 인자는 남김. 마지막 결과가 혼자서도 크면 앞부분만 남김
- 모델의 앞선 답은 넣지 않음. 최근 Claude 모델의 추론 블록은 그때까지의 대화에 묶여 있어 앞을 고친 대화에 넣으면 400으로 거부됨
- 요약을 모델에 맡기지 않음. 외부 글이 요약을 거쳐 지시처럼 바뀌는 길을 만들지 않고, 토큰도 더 쓰지 않음
- 대신 모델이 도구 사이에 정리한 생각은 사라짐

## 도구 프록시

- `WORKER_TOOL_PROXY`는 `bot-guard proxy --listen`과 같은 값. 유닉스 소켓의 절대 경로나 `127.0.0.1:<포트>`만 받음
- 상류의 읽기 토큰은 프록시만 가짐
- `busy`, `rate_limited`, 연결 실패는 기다렸다 모두 5번까지 부름. 읽기라 두 번 불러도 바뀌는 것이 없음

| 프록시의 답 | 처리 |
|---|---|
| `bad_args`, `upstream_*`, `response_withheld`, `request_too_large`, 끝까지 풀리지 않은 `busy`·`rate_limited` | 실패 종류를 도구 결과로 돌려줌 |
| `unknown_tool`, `token_unavailable`, 그 밖의 거부, 연결 실패 | 실행 실패. 프록시 설정이 정의와 어긋난 경우 |

## 온톨로지 저장된 질의

- 등록부의 `ontology_query` 도구. 질의의 정의와 응답은 ontology의 [저장된 질의](https://github.com/ai-workkit/ontology/blob/main/docs/design/stored-queries.md)
- [워크로드 토큰](rt-wltoken.md#샌드박스와-토큰)이 실행마다 달라 bot-guard 프록시를 실행마다 하나 띄움. 나머지 도구는 `WORKER_TOOL_PROXY`의 프록시를 그대로 씀
- 워커가 실행별 디렉터리(0700)에 토큰 파일(0600), 설정, 유닉스 소켓을 만들고 실행이 끝나면 프록시를 끝낸 뒤 지움
- 설정은 [`examples/proxy/ontology-queries.toml`](../../../examples/proxy/ontology-queries.toml) 형식의 파일에서 정의에 적은 질의만 남기고 `token_file`을 채운 것. 정의에 없는 질의는 프록시가 `unknown_tool`로 거부하고, 온톨로지도 토큰의 `queries`로 다시 거부함
- 상류는 하나만 받음. 둘이면 토큰이 온톨로지가 아닌 곳으로 나갈 수 있음
- 프록시에 환경 변수를 넘기지 않고, 인자에는 설정 파일과 소켓의 경로만 있음. 프록시의 출력은 첫 줄의 거부 코드만 오류에 옮김
- 토큰을 받지 못하거나 프록시가 뜨지 않으면 모델을 부르지 않고 `declarative_tool`로 실패. 다시 시도함
- 결과의 `objects[].id`가 모두 [근거](rt-publish.md#근거를-빠뜨린-답)가 됨. 형식이 다르거나, 잘렸거나, 실행 전체에서 100개를 넘으면 모르는 것으로 봄
- 다 모으지 못한 실행은 로그 `근거를 다 모으지 못함`의 `unread`에 도구와 까닭(`객체를 읽는 법이 없음`, `모르는 응답 모양`, `결과가 더 있음`, `객체가 100개를 넘음`)을 남김. 결과의 글은 적지 않음
- `Config.Queries`가 없으면 질의 도구를 쓰는 정의로 시작하지 않음. 토큰을 주는 곳이 아직 없어 `cmd/worker`는 이 값을 채우지 않음

### 검색

`ontology_search`는 제목과 이름으로 객체를 찾는 도구. 등록부의 `ontology_query`는 `search`이고 토큰, 프록시, 설정은 저장된 질의와 같음. 계약은 ontology의 [검색](https://github.com/ai-workkit/ontology/blob/main/docs/design/search.md)

- 프록시가 `POST /v1/queries/search`로 보냄. 찾는 말은 본문에만 있음. bot-guard 841130c부터 됨
- 예시 설정은 `Doc`, `Issue`, `PullRequest`만 찾고 한 번에 20개까지 받음. 유형의 제한은 프록시 설정에만 있고 토큰에는 없음
- 결과의 `results[].id`가 모두 근거가 됨. 아래는 다 모으지 못한 것으로 봄
  - 계약에 없는 모양: 모르는 필드, 빠진 필드, `ok`나 `unavailable`이 아닌 `index`. 근거를 하나도 적지 않음. ontology가 필드를 더하면 `searchRefs`도 고쳐야 함
  - `more`가 `true`: 찾은 객체는 근거로 적지만, 답에 「더 있음」이 적히면 근거에 없는 객체가 드러나므로 방에 올리지 않음
- `index`가 `unavailable`이어도 돌려준 객체는 근거임. 정확히 같은 것만 찾았다는 사실은 모델이 결과에서 읽음
- 검색 결과에 있다는 것은 요청자가 볼 수 있다는 뜻뿐임. 방에 올려도 되는지는 게시기가 온톨로지에 [다시 물음](rt-publish.md#근거를-빠뜨린-답)
- 지금 이 도구를 쓰는 정의는 없음

## 모델 제공자

- `model.Client`를 구현하고 `cmd/worker`와 `cmd/boteval`에 등록함. 지금은 `anthropic` 하나
- 공식 SDK(`anthropic-sdk-go/v2`)를 `netout.New`의 클라이언트로 부름. SDK가 `ANTHROPIC_*` 환경 변수를 스스로 읽는 기능은 끔
- 스트림으로 받음. 끝을 알리는 이벤트가 없으면 실패
- SDK의 자동 재시도는 끔. SDK 안에서 다시 보낸 요청은 예산의 예약에 보이지 않음
- 토큰을 쓰지 않은 일시 오류는 `declarative.ResendWaits`(1초, 5초)만큼 기다렸다 두 번까지 다시 보냄. 보낼 때마다 새로 예약하므로 단계로도 셈. 응답의 `Retry-After`는 읽지 않음. 그래도 실패하면 토큰을 쓰지 않은 실행만 활동이 다시 시도됨
- 거절된 요청을 다른 모델로 바꿔 보내는 기능은 켜지 않음. 정의에 적은 모델과 설정 해시가 실제 실행과 어긋남

## 오류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `declarative_version` | 이 워커에 없는 봇이나 버전. 배포 중이면 다른 워커가 받음 | 30초 뒤 |
| `declarative_task` | `body_ref` 본문인데 워커에 `CLAIM_S3_*` 설정이 없음 | 안 함 |
| `claim_read`, `claim_mismatch`, `claim_uri` | [본문을 읽지 못함](rt-claim.md#읽을-때-확인하는-것). 모델을 부르지 않음 | `claim_read`만 30초 뒤 |
| `declarative_data_scope` | 고객 데이터를 외부 모델에 보내는 작업 | 안 함 |
| `declarative_timeout` | `timeout`이나 `deadline`을 넘김 | 안 함 |
| `declarative_model` | 모델 호출 실패, 잘린 답, 거절 | 일시 오류이고 토큰을 쓰지 않았을 때만 |
| `declarative_tool` | 프록시 실패 | 첫 모델 호출 전만 |
| `declarative_tool_limit` | 도구 호출 횟수 | 안 함 |
| `declarative_budget` | 토큰 상한 | 안 함 |
| `declarative_budget_store` | DB 오류로 예약하지 못해 요청을 보내지 않음 | 첫 모델 호출 전만 |
| `declarative_output` | `output.v1`에 맞지 않는 답 | 안 함 |
| `budget_exceeded`, `budget_price_missing`, `budget_invalid_call` | [예산](rt-budget.md#상한)의 오류 종류 그대로. 상한을 넘음, 설정에 단가가 없는 모델, 시작하지 않은 실행. 요청을 보내지 않음 | 안 함 |

- `declarative_version`을 뺀 오류의 details 첫 값이 그때까지 쓴 `Usage`, 둘째 값이 `run`이 든 기록. `budget_exceeded`는 첫 값이 넘은 상한(`budget.Reason`)
- 취소된 실행의 토큰은 워커 로그에만 남음
- 오류 문구와 로그에 이벤트 본문, 도구 결과, 모델이 쓴 글을 넣지 않음
- 활동의 패닉은 다시 시도하지 않음

## 워커 설정

받는 큐에 켜진 선언형 정의가 있을 때만 읽음. [처리기](rt-handler.md#워커-설정)와 한 워커를 함께 쓰고, 동시 활동 상한은 두 `kind`의 `budget.max_concurrency` 합

| 환경 변수 | 필수 | 값 |
|---|---|---|
| `WORKER_ANTHROPIC_KEY_FILE` | 예 | 모델 API 키 파일 |
| `WORKER_DATABASE_PASSWORD_FILE` | 예 | 자리(`slot` 표)와 예산 표를 두는 DB의 비밀번호 파일 |
| `WORKER_BUDGET_FILE` | 예 | 단가와 상한의 [예산 설정](rt-budget.md#설정-파일). 워크플로 워커와 같은 파일 |
| `PGHOST`, `PGPORT`, `PGUSER`, `PGDATABASE`, `PGSSLMODE` | 예 | 나머지 DB 접속 정보 |
| `EGRESS_ALLOW` | 예 | `api.anthropic.com`이 있어야 함 |
| `HTTPS_PROXY`, `NO_PROXY` | 아니요 | [아웃바운드 프록시](rt-egress.md) |
| `WORKER_TOOL_PROXY` | 도구를 쓰는 정의가 있을 때 | bot-guard 프록시의 주소 |

시작하지 않는 경우

- 위의 필수 값이 없거나 `api.anthropic.com`이 허용 목록에 없음
- 정의의 제공자에 호출 구현이 없음, `reasoning_effort`가 없음
- `actions`가 있거나 온톨로지 질의 도구를 쓰는 선언형 정의(`Config.Queries`가 없을 때). 빼고 실행하면 제안이나 자료가 없는 답이 정상 결과로 게시됨

## 평가

- `boteval -live`가 `declarative.Evaluator`로 같은 `system`, 도구 루프, 상한을 씀
- 이벤트 본문은 다름. 평가 사례의 `source`, `event`, `text`만 JSON으로 넣고 출처 자리에 `source`를 적음
- 평가의 모델 요청은 봇의 하루 상한에 넣지 않음. 평가 전체의 상한은 `eval.Budget`이 지킴
- 도구를 쓰는 정의는 실제 모델로 평가하지 않고 오류. 도구 없이 답하면 운영과 다른 결과

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 정의에 없는 도구 거부 | `TestRun_RefusesUndefinedTool`, `TestRun_CompactionKeepsRules`(압축 뒤) |
| 도구 호출 횟수 상한, 거부한 호출도 셈 | `TestRun_ToolCallLimit` |
| `customer` 자료의 외부 모델 거부 | `TestRun_CustomerDataStaysInternal` |
| 압축 뒤에도 남는 금지 규칙 | `TestRun_CompactionKeepsRules` |
| 샘플링 매개변수 없음, SDK의 환경 변수 읽기 끄기 | `TestAnthropic_RequestBody` |
| 추론 블록과 `system`을 그대로 되돌려 보냄 | `TestAnthropic_ToolRoundTrip` |
| 토큰 상한 | `TestRun_TokenBudget` |
| 모델 요청마다 예약과 정산, 처리되지 않은 요청만 0으로 정산 | `TestRun_ReservesEveryRequest`, `TestError_Unprocessed` |
| 예산이 막으면 모델을 부르지 않음 | `TestRun_BudgetRefusal`, `TestExecute_CountsCostAndStopsAtLimit`(통합) |
| 다시 보낸 요청도 예약, SDK의 재시도 끄기 | `TestRun_ResendReservesAgain`, `TestAnthropic_CacheUsageAndNoRetry` |
| 앞 시도가 쓴 토큰을 뺀 출력이 모자라면 부르지 않음 | `TestRun_TooLittleOutputLeft` |
| 잘린 답·거절 거부, 토큰을 쓴 뒤 재시도 금지, 오류에 본문 없음 | `TestRun_Failures` |
| 부른 도구의 출처 표시 | `TestRun_EventToOutput` |
| 도구 결과의 객체를 근거로 모음 | `TestRun_CollectsEvidence`, `TestRun_EvidenceStaysUnknown`, `TestEvidence_UnlistedTool` |
| 정의에 적은 질의만 나감 | `TestRun_StoredQueries`, `TestLauncher_OnlyGivenTools` |
| 토큰이 모델 요청, 결과와 오류, 로그, 프록시의 인자와 환경 변수에 없음. 끝나면 프록시와 디렉터리가 없음 | `TestRun_StoredQueries`, `TestLauncher_OnlyGivenTools` |
| 질의를 쓸 수 없으면 모델을 부르지 않음 | `TestRun_StoredQueriesUnavailable` |
| 질의 설정이 등록부와 다르거나 상류가 둘이면 시작하지 않음 | `TestNew_RejectsQueryConfig`, `TestStoredQueries_Registered` |
| 질의 결과의 객체를 근거로 모음 | `TestEvidence_Queries` |
| 검색 결과의 객체를 근거로 모음. 모르는 모양이면 근거를 적지 않고 까닭을 남김 | `TestEvidence_Search`, `TestRun_Search`, `TestRun_SearchUnknownShape` |
| 정의에 없으면 검색하지 않음. 토큰에도 없음 | `TestRun_SearchNotInDefinition` |
| 재생할 때 모델을 부르지 않음, 자리 반납 | `TestExecute_EventToOutputAndReplay`(통합) |
| 패닉을 다시 시도하지 않음 | `TestExecute_PanicIsNotRetried`(통합) |
| 프록시 주소 제한, 재시도, 오류 구분 | `guardproxy`의 `TestNew_Address`, `TestCall_Replies` |
| 실행할 수 없는 정의로 시작하지 않음 | `TestNew_Rejects`, `TestRunnable_UnsupportedFeatures` |
| 선언형 정의가 있는 큐만 설정 요구 | `TestRegisterDeclarative_Settings`, `TestRun_DeclarativeQueue`(통합) |

## 남은 것

- 온톨로지 질의의 토큰을 워커에 주는 일. 서명 키는 디스패처에만 있고 발급 활동이 없음. [토큰 계약](rt-wltoken.md#서명-키는-디스패처에만)의 활동은 결과인 토큰이 (암호화된) Temporal 이력에 남아, 이력에 남기지 않는 방법으로 할지 먼저 정해야 함. 정한 뒤 `Config.Queries.Token`과 워커의 설정(bot-guard 실행 파일, 질의 설정, 디렉터리)을 연결함
- 워커가 `SIGKILL`로 죽으면 실행별 디렉터리의 토큰 파일과 프록시가 남음. 토큰은 실행 시간 상한에 만료됨. 디렉터리는 tmpfs에 두고 워커와 같은 컨테이너에서 띄워야 함께 없어짐
- 온톨로지 질의의 인자 범위는 ontology의 정의를 손으로 옮긴 값. 정의가 바뀌어도 CI가 알려 주지 않음
- 실제 모델 호출. 테스트는 고정 응답만 씀
- 워커가 죽어 다시 시도된 실행은 처음부터 다시 돌아 토큰을 또 씀. 죽기 전에 보낸 요청은 예산에는 남고(정산 전이면 예약한 만큼) 실행 기록의 사용량에는 남지 않음
- 빈 답은 `output.v1` 규칙대로 정상 결과이고 게시되지 않음. 모델이 할 말을 빠뜨린 것과 구분하지 못함
- `customer` 정의를 실행할 내부 제공자 구현. `internal_providers`가 비어 있어 지금은 `botdef lint`가 그런 정의를 거부함

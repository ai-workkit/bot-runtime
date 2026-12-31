# 하루 실행 수·비용과 실행당 토큰·단계·비용 상한

- 작업: `rt.budget.impl`(#23)
- 앞 계약: [봇 정의의 `budget`](rt-def-schema.md#budget), [동시 실행 상한](rt-slots.md)
- 코드: `budget/daily.go`, `budget/api.go`(HTTP API), `cmd/budget-api/`(API를 띄우는 프로세스), `migrations/0005_budget.sql`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 처리기 활동에 연결 | 정해지지 않음 |
| Actions 워크플로에서 토큰을 받아 API를 부르기 | review-bot |
| 인터넷에서 API까지의 경로와 TLS, 요청 수 제한 | bot-deploy |
| 알림을 알림 방에 올리는 게시기 | #28. [계약](rt-publish.md#예산-알림) |
| 상한을 넘은 봇의 자동 멈춤과 해제 | #46. [계약](rt-killswitch.md#하루-비용-상한-자동-멈춤) |
| 역할의 `GRANT`, 설정 파일 배포 | bot-deploy |

## 상한

| 이유(`reason`) | 상한 | 확인하는 때 |
|---|---|---|
| `daily_runs` | 정의의 `max_runs_per_day` | 실행 시작 |
| `daily_cost` | 정의의 `max_cost_per_day` | 실행 시작, 모델 호출 전 |
| `usage_spike` | 설정의 `spike` | 실행 시작, 모델 호출 전 |
| `run_steps` | 정의의 `max_steps_per_run`. 없으면 설정의 값 | 모델 호출 전 |
| `run_tokens` | 정의의 `max_tokens_per_run` | 모델 호출 전 |
| `run_cost` | 정의의 `max_cost_per_run`. 없으면 `max_cost_per_day` | 모델 호출 전 |

- 상한과 같은 값까지는 허용. 하루 경계는 UTC
- 넘으면 `budget_exceeded` 종류의 `ApplicationError`로 끝남. 다시 시도하지 않고, 첫 `Details`가 이유
- 단계 하나는 모델 호출 하나
- 실행은 시작한 날에 한 번 셈. 같은 `run_id`(작업의 `task_id`)로 다시 시작하면 세지 않고, 토큰·단계·비용은 이어서 셈
- 호출의 비용은 예약한 날에 셈. 자정을 넘긴 실행은 다음 날의 비용 상한을 씀
- 상한은 확인할 때마다 정의에서 읽음. 도는 실행의 다음 호출에도 바뀐 값이 적용됨
- `Start`는 [새 실행이 차단된 봇](rt-killswitch.md#새-실행-차단)이면 `bot_blocked`로 거부

## 예약과 정산

1. 호출 전에 가장 큰 비용을 예약. 입력 상한 × 입력 쪽 단가 중 가장 비싼 값 + 출력 상한 × 단가 중 가장 비싼 값. 상한을 넘으면 요청을 보내지 않음
2. 출력 상한은 `max_tokens_per_run`에서 남은 만큼으로 줄여 돌려줌. 부르는 쪽은 이 값을 모델 요청의 출력 상한으로 씀
3. 응답의 사용량으로 정산. 예약과의 차이만큼 하루 비용을 고침

- 사용량을 모르면 0으로 치지 않고 예약한 값이 쓴 값이 됨. 응답에 사용량이 없음, 입력이나 출력이 0, 음수이거나 10억을 넘음, 워커가 정산 전에 죽음, 정산 실패가 해당
- 실패한 호출은 `send`가 사용량을 돌려준 경우만 그 값으로 정산. 연결 전 실패나 429처럼 처리되지 않은 것이 분명하면 0으로 채운 `Usage`를 돌려줌
- 전송마다 새로 예약함. 활동의 재시도도 앞 시도가 쓴 토큰 위에 더함. SDK 안의 재시도는 예약에 보이지 않으므로 끔
- 겹쳐 보낸 호출의 예약이 모두 하루 비용에 들어가 있어 동시에 불러도 상한을 넘지 않음. 대신 예약이 큰 호출이 도는 동안 다른 실행이 먼저 막힐 수 있음
- 모델이 예약보다 많이 썼다고 알리면 그대로 적고 다음 호출부터 막음
- 비용은 1e-9 USD 정수로 셈. 호출마다 올림

### 워커가 모델을 부르다 죽은 실행(#189)

죽은 호출은 예약한 만큼 쓴 것으로 셈. 선언형 실행이 다시 부르려면 예약 하나와 다시 부를 자리가 모두 `max_tokens_per_run` 안에 있어야 함

| 값 | 토큰 | 코드 |
|---|---|---|
| 죽은 호출의 예약 | 입력 + 32,000 | `botdef.MaxReplyTokens` |
| 다시 부르는 데 필요한 가장 작은 자리 | 입력 + 1,024 | `botdef.MinReplyTokens` |
| 다시 부를 수 있는 가장 작은 상한 | 33,024 + 입력 × 2 | `TestRun_AgainAfterDeadWorker` |

- 정한 것: 적게 세지 않고 그대로 둠. 모르는 사용량을 예약보다 적게 세면 상한을 넘겨 쓸 수 있음. 대신 `botdef lint`가 33,024보다 작은 선언형 정의를 경고함(종료 코드는 0)
- 경고는 입력을 빼고 셈. 이벤트와 도구 설명의 크기는 실행마다 달라 정의만 보고 알 수 없음. 경고가 나오면 반드시 다시 부르지 못하고, 나오지 않아도 입력이 크면 다시 부르지 못할 수 있음
- 첫 호출에서 죽은 경우의 값. 앞 호출이 쓴 토큰이 있으면 그만큼 더 필요함
- 상한이 33,024보다 작으면 첫 호출이 남은 상한을 모두 예약하거나 1,024토큰도 남기지 않음
- 토큰이 남아도 `max_steps_per_run`이 1이거나 비용 상한에 닿으면 다시 부르지 못함. 단가는 정의에 없어 경고하지 않음
- 에이전트는 실행 전체를 예약하므로 상한을 올려도 다시 부르지 못함. 경고하지 않음

입력 크기를 모르는 실행(에이전트 CLI, 밖에서 도는 봇)

- 실행 전체를 호출 하나로 예약. 입력은 0, 출력 상한은 입력까지 합친 토큰
- 전체를 가장 비싼 단가로 예약하므로 `max_tokens_per_run` × 가장 비싼 단가가 `max_cost_per_run`과 `max_cost_per_day`보다 크면 시작하지 못함
- 실행 안의 단계 수는 셀 수 없음

## 급증

- 오늘 정산한 토큰이 직전 `days`일 가운데 봇을 쓴 날의 하루 평균 × `multiplier`와 `min_tokens`에 모두 닿으면 그날이 끝날 때까지 새 실행과 새 호출을 막음
- 직전 기간에 쓴 날이 없으면 판단하지 않음. 새 봇의 첫날은 나머지 상한이 막음
- 비용이 아니라 토큰으로 비교. 단가가 0인 사내 모델의 반복 호출도 잡고, 단가를 바꾼 날을 급증으로 보지 않음
- 정산 전의 예약은 넣지 않음. 실행 전체를 예약하는 봇이 예약만으로 막히지 않게 함

## 설정 파일

배포 환경마다 다른 값이라 정의에 두지 않음. `budget.ReadConfig`가 읽음

```yaml
max_steps_per_run: 50 # 정의에 max_steps_per_run이 없는 봇의 상한
spike: {days: 7, multiplier: 5, min_tokens: 200000}
prices: # 100만 토큰당 USD
  - {provider: example-provider, name: example-model, input: 1, cache_read: 0.1, cache_write: 2, output: 5}
```

- 위 값은 예시이고 측정하거나 운영에서 정한 값이 아님
- `provider`와 `name`은 정의의 `models`와 같은 값. 단가가 없는 모델은 부르기 전에 `budget_price_missing`으로 거부
- 단가 네 개 모두 필수, 0~1000. 무료 모델은 0을 적음. 캐시 쓰기를 따로 받지 않는 제공자는 `cache_write`에 `input`과 같은 값을 적음
- 모르는 필드, 빠진 값, 같은 모델 두 번은 거부

## 워커에 연결하는 방법

```go
config, err := budget.ReadConfig(path)
daily, err := budget.OpenDaily(ctx, databaseURL, config, limits) // limits: 봇 id → 정의의 budget

// 활동
if err := daily.Start(ctx, t.BotID, t.TaskID); err != nil {
	return out, err
}
err := daily.Call(ctx, t.BotID, t.TaskID, budget.Call{
	Provider: m.Provider, Model: m.Name, InputTokens: inputUpperBound, MaxOutputTokens: 4096,
}, func(ctx context.Context, maxOutput int64) (*budget.Usage, error) {
	// 모델 요청 하나. 사용량을 모르면 nil
})
```

- 모델을 쓰지 않는 처리기 봇도 `Start`를 부름
- `Daily`의 오류를 `%w`로 감싸지 않고 돌려줌. Temporal은 가장 바깥 오류의 타입만 보므로 감싸면 `budget_exceeded`가 사라지고 활동을 다시 시도함
- `Usage.InputTokens`는 캐시에서 읽거나 쓴 토큰을 뺀 수. 합쳐서 알려 주는 제공자는 빼서 넣음
- `SendNotices`는 보내지 않은 초과를 하나씩 넘김. 봇, UTC 날짜, 이유마다 한 번. 보낸 뒤 적기 전에 프로세스가 죽으면 한 번 더 보냄
- `Clean`은 30일이 지난 실행과 호출의 행을 지움. 하루 사용량은 남김. 주기적으로 부르는 프로세스는 아직 없음

- 워크플로는 활동을 부르기 전에 `budget.Begin(ctx, botID, taskID, deadline)`으로 `Start`를 로컬 활동으로 부름. 워커에는 `Daily.Register`로 등록함([task.v1 워크플로](rt-task-workflow.md)). 선언형 활동은 모델 요청마다([선언형](rt-decl.md#상한)), 에이전트 활동은 실행마다([에이전트](rt-agent.md#예산)) `Call`을 부름

## HTTP API

공용 워커 밖에서 모델을 부르는 봇이 씀. 봇 id는 본문이 아니라 `NewAPI`에 넘긴 인증 함수가 정함

| 요청 | 본문 | 성공 |
|---|---|---|
| `POST /v1/budget/runs` | `run_id` | 200 `{}` |
| `POST /v1/budget/calls` | `run_id`, `call_id`, `provider`, `model`, `input_tokens`, `max_output_tokens` | 200 `{"max_output_tokens": 500}` |
| `POST /v1/budget/usage` | `run_id`, `call_id`, `usage`(`input_tokens`, `cache_read_tokens`, `cache_write_tokens`, `output_tokens`) | 200 `{}` |

- `call_id`는 전송마다 새 값. 응답을 받지 못해 같은 값으로 다시 부르면 처음 예약을 돌려주고, 정산한 뒤에는 거부
- 사용량을 모르면 `usage`를 빼고 보냄. 보내지 않아도 예약은 그대로 남음
- 하나라도 실패하면 모델을 부르지 않아야 함. 이 API는 밖에서 도는 봇의 호출을 직접 막지 못함

| 상태 | `error` | 뜻 |
|---|---|---|
| 400 | `invalid_body` | JSON이 아님, 모르는 필드, 8KiB 초과 |
| 401 | `unauthenticated` | 인증 실패. [부르는 쪽 확인](#부르는-쪽-확인)의 조건 하나라도 어긋남. 이유는 로그에만 적음 |
| 403 | `budget_exceeded` | 상한을 넘음. `reason`에 이유 |
| 422 | `budget_price_missing`, `budget_invalid_call`, `bot_blocked` 등 | 단가 없음, 시작하지 않은 실행, 이미 쓴 `call_id`, 새 실행이 차단된 봇 |
| 503 | `unavailable` | DB 오류. 다시 시도 |

## `cmd/budget-api`

| 환경 변수 | 값 |
|---|---|
| `BUDGET_API_LISTEN_ADDRESS` | `:8080` 같은 주소. 기본값 없음 |
| `BUDGET_API_DATABASE_PASSWORD_FILE` | DB 비밀번호 파일. 나머지 접속 정보는 `PGHOST` 같은 libpq 변수 |
| `BUDGET_API_BUDGET_FILE` | [예산 설정 파일](#설정-파일). 워커와 같은 파일 |
| `BOTS_DIR` | 정의 디렉터리들의 상위 디렉터리 |
| `BUDGET_API_OIDC_ISSUER_URL` | 토큰 발급자. GitHub은 `https://token.actions.githubusercontent.com` |
| `BUDGET_API_OIDC_AUDIENCE` | 토큰의 `aud`. 이 API에만 쓰는 값 |
| `BUDGET_API_REPOSITORIES` | 봇의 워크플로를 부를 수 있는 저장소. `소유자/저장소`를 쉼표로 구분. 와일드카드 없음 |
| `EGRESS_ALLOW` | 발급자의 호스트가 있어야 시작함([규칙](rt-egress.md)) |
| `HTTPS_PROXY`, `NO_PROXY` | 관문과 같음 |

- 위 일곱 가운데 하나라도 비면 주소를 열지 않고 빠진 이름을 모두 적은 뒤 종료 코드 2. 파일, 발급자, DB의 오류는 1
- `GET /healthz`는 인증 없이 200. DB는 보지 않음
- 평문 HTTP로 받음. TLS는 앞단 프록시가 종료
- 시간 상한과 종료는 [codec-server](rt-codec.md#cmdcodec-server)와 같음

### 부르는 쪽 확인

GitHub Actions의 [OIDC 토큰](https://docs.github.com/en/actions/reference/security/oidc)을 `Authorization: Bearer`로 받음. 오래 쓰는 비밀값을 봇 저장소에 두지 않음

| 확인 | 값 |
|---|---|
| 서명, `iss`, `aud`, `exp` | go-oidc가 발급자의 공개 키로 확인. codec-server와 같은 코드(`internal/oidcbearer`) |
| `repository` | `BUDGET_API_REPOSITORIES`에 있음. 재사용 워크플로를 부른 저장소 |
| `job_workflow_ref` | `@` 앞이 켜진 정의 하나의 `external.workflow`와 같음. 봇 id는 이 정의의 것 |

- 정의는 요청마다 다시 읽음. 봇을 끄거나 정의를 지우면 다음 요청부터 거부. 켜진 정의 둘이 같은 워크플로를 쓰면 둘 다 거부
- `@` 뒤는 `refs/…`이거나 커밋 SHA여야 하고 값은 보지 않음. 허용한 저장소에 쓸 수 있는 사람은 다른 커밋의 같은 워크플로로 그 봇의 예산을 쓸 수 있음. 포크의 PR은 토큰을 받지 못함
- 토큰은 만료 전까지 여러 번 쓸 수 있음. 앞단 프록시의 로그에 `Authorization`을 남기지 않아야 함

봇이 할 일

- job에 `id-token: write`. PR 코드를 실행하는 job에는 주지 않음
- `run_id`는 `<GITHUB_RUN_ID>-<GITHUB_RUN_ATTEMPT>`. 다시 돌린 실행도 하루 실행 수에 들어감
- 모델을 부르기 전에 `runs`와 `calls`, 받은 뒤에 `usage`. 실행이 끝난 뒤 사용량만 보내면 상한을 지키지 못함

`bots/review-bot`의 정의

- `enabled: false`이고 `models`와 토큰, 비용이 비어 있음. 모델 제공자가 정해지지 않음(ai-workkit/review-bot#4)
- 켜는 PR이 `models`, `max_tokens_per_run`, `max_cost_per_day`를 채우고 예산 설정 파일에 단가를 더함. 그 전에는 토큰이 맞아도 401

## 권한

[앞 계약의 권한](rt-slots.md#권한)에 더할 것

| 역할 | 권한 |
|---|---|
| 워커(`bot_worker`), API(`bot_budget_api`) | `budget_day`, `budget_run`, `budget_call`의 `SELECT`, `INSERT`, `UPDATE`. `budget_notice`의 `SELECT`, `INSERT` |
| `SendNotices`를 부르는 게시기 | `budget_notice`의 `SELECT`, `UPDATE (sent_at)` |
| `Clean`을 부르는 역할 | `budget_run`의 `SELECT`, `DELETE` |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 하루 비용 상한 | `TestDailyCost_Limit`, `TestDailyCost_StopsStart`(통합) |
| 단가 없는 모델 거부 | `TestDailyCall_Refuses`, `TestAPI_Refuses`(통합) |
| 하루 실행 수 | `TestDailyRuns_Limit`, `TestDailyRuns_StartAgain`(통합) |
| 하루 경계(UTC) | `TestDaily_UTCBoundary`(통합) |
| 실행당 단계·토큰·비용 | `TestDailyCall_RunLimits`, `TestDailyCall_ConcurrentInRun`(통합) |
| 모르는 사용량을 0으로 치지 않음 | `TestDailyCall_Settles`(통합), `TestUsageKnown` |
| 상한이 작아 워커가 죽으면 다시 부르지 못하는 정의를 알림 | `TestWarnings`, `TestWarnings_TokensOnlyDeclarative`(`botdef`), `TestRun_AgainAfterDeadWorker`(통합, `worker/declarative`) |
| 취소된 실행의 정산 | `TestDailyCall_SettlesAfterCancel`(통합) |
| 겹친 정산을 한 번만 셈 | `TestDaily_SettleTogether`(통합) |
| 급증 차단 | `TestDaily_Spike`(통합) |
| 한 번만 알림 | `TestDaily_Notices`(통합) |
| 다시 시도하지 않는 오류 | `TestDaily_UnknownBot` 등(통합) |
| API 인증, 봇 id를 본문으로 받지 않음 | `TestAPI`, `TestAPI_Refuses`(통합) |
| 발급자, 대상, 만료, 저장소, 워크플로 | `TestAuthenticator`(`cmd/budget-api`) |
| 꺼진 봇과 겹친 워크플로 거부, 정의를 다시 읽음 | `TestAuthenticator_Definitions` |
| 설정이 빠지면 열지 않음 | `TestRun_MissingSettings`, `TestRun_StartFailures` |
| 거부한 요청을 세지 않음, 상한 초과 거부, 토큰이 로그에 없음 | `TestRun`(통합) |

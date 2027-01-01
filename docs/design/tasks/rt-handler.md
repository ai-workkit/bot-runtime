# Go 처리기 등록과 실행

- 작업: `rt.handler.impl`(#26)
- 앞 계약: [봇 정의 bot.v1](rt-def-schema.md), [작업 메시지 task.v1과 output.v1](rt-task.md), [트리거 라우팅](rt-route.md), [작업 큐](rt-queues.md)
- 코드: `handler/handler.go`(인터페이스와 활동), `handler/example/`(예제), `cmd/worker/`(처리기 목록과 워커)

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 활동을 부르는 워크플로 | [task.v1 워크플로](rt-task-workflow.md) |
| 동시 실행·하루 상한 | #22, #23 |
| 처리기가 쓸 모델·도구 클라이언트. 에이전트는 [아래](#에이전트에-맡기기) | 정해지지 않음. 선언형(#25)의 `model/`과 `guardproxy/`를 쓸 수 있음 |
| 출력 게시 | #28 |
| 제안을 정의의 `actions`와 대조하고 제출 | [제안 제출](rt-propose.md) |
| `record.Run` 기록 | [실행 기록](rt-record.md) |

## 인터페이스

```go
type Handler interface {
	Handle(ctx context.Context, t task.Task) (task.Output, []ProposedAction, error)
}

type ProposedAction struct {
	Action       string         // 액션 유형 id
	Params       map[string]any
	Reason       string
	EvidenceRefs []string
	Attachments  []Attachment // Name, Content. 타입이 attachment인 파라미터가 Name으로 가리킴
}
```

- 게시·변경 토큰을 받는 인자가 없음. 글은 출력으로, 변경은 제안으로만 냄
- 출력은 `t.NewOutput`으로 만듦. 게시 대상과 표시는 여기서 정해짐
- 실행 중에 읽은 도구의 결과는 `Result.ReadOrigins`에 `task.ToolOrigin(<도구 이름>)`으로 적음. 런타임은 처리기가 무엇을 읽었는지 알 수 없음. 도구의 출처가 있거나 정의에 `tools`가 있는 답은 근거를 적어도 방에 올라가지 않고 요청자에게만 감([근거](rt-publish.md#근거를-빠뜨린-답))
- `ctx`가 끝나면 돌아와야 함. 무시하는 처리기는 `timeout`이 지나도 1분 뒤 서버의 상한까지 자리를 차지함
- 같은 작업으로 두 번 이상 불릴 수 있음. 바깥에 남기는 일은 `t.TaskID`로 중복을 막음
- 봇 고유 속성은 `runrecord.Set(ctx, ...)`으로 [실행 기록](rt-record.md#활동이-남기는-값)에 더함. 결과의 `run`이나 오류의 details로 나감
- 처리기가 따로 띄운 고루틴의 패닉은 활동이 잡지 못하고 워커 프로세스가 끝남
- `ProposedAction`의 필드는 온톨로지 제안 API의 본문과 같음([제안 제출](rt-propose.md)). bot-record의 `record.ProposedAction`은 `params`가 없어 액션을 실행할 값을 담지 못함

## 에이전트에 맡기기

- 작업: `fu.bot-runtime.194`(#194)
- 코드: `handler/delegate.go`, `worker/agent/agent.go`의 `Delegate`, `workflow/task.go`의 `callHandler`

```go
value, err := handler.Delegate(ctx, handler.AgentJob{Prompt: prompt, AnswerSchema: schema})
if err != nil {
	return task.Output{}, nil, err // 처음에는 ErrDelegated. 감싸도 되지만 반드시 이 오류로 끝남
}
out, err := t.NewOutput(task.Result{Body: render(value), ReadOrigins: []string{task.OriginAgentSandbox}})
```

```text
워크플로 ── handler.run ──▶ 처리기: Delegate가 ErrDelegated       결과는 AgentJob
        ── agent.delegate ─▶ agent 큐의 샌드박스 호스트에서 CLI     결과는 형식을 확인한 답
        ── handler.resume ─▶ 처리기를 처음부터: Delegate가 답을 줌  결과는 출력과 제안
```

| 정한 것 | 이유 |
|---|---|
| 처리기를 두 번 부름 | 처리기는 활동 안에서 돌아 다른 활동을 부를 수 없음. 처리기에 Temporal 클라이언트를 주면 워크플로를 시작할 권한이 생기고, 에이전트가 도는 30분 동안 처리기의 자리를 잡고 있음 |
| 처음부터 다시 부름. 중간 상태를 넘기지 않음 | 처리기는 원래 같은 작업으로 여러 번 불릴 수 있어야 함. 처리기의 코드는 `Delegate`가 답을 돌려주는 함수인 것처럼 적으면 됨 |
| 실행 하나에 일 하나 | 이슈가 정한 범위. 여럿이면 실행당 토큰 상한을 나누는 규칙이 필요함 |
| 처리기가 정하는 것은 글과 답의 형식뿐 | CLI, 모델, 도구, 샌드박스 정책은 정의에서만 나옴. 처리기가 정의보다 넓은 권한을 부탁할 자리가 없음 |
| 에이전트가 실패하면 실행이 실패 | `agent.run`과 같음. 처리기에 실패를 넘기면 답이 없는데 있는 것처럼 끝낼 수 있음 |

정의

- `kind: handler`에 `agent`(`cli`, `sandbox_policy`)를 적고 `models`를 정확히 하나 적음. 모델이 없거나 둘 이상인 처리기에는 `agent`를 적을 수 없음
- `tools`는 모두 에이전트에 넘어감. 처리기만 쓸 도구를 따로 적을 자리는 없음
- 모델을 적으면 `max_tokens_per_run`과 `max_cost_per_day`가 1 이상이나 0보다 큰 값이어야 해서, 모델이 없던 정의에 에이전트를 더하면 예산 상향으로 런타임 담당의 승인이 필요함

정의에 `agent`가 없으면 부를 수 없음

1. `Delegate`가 `ErrNoAgent`를 돌려주고 맡긴 일을 남기지 않음. 처리기가 오류를 삼켜도 워크플로는 에이전트를 부르지 않음
2. 에이전트 워커는 `agent`가 있는 정의만 읽음. 맡긴 일을 받아도 `agent_version`

`agent.run`과 같은 규칙

| 규칙 | 같은 이유 |
|---|---|
| 예산 | 실행은 `budget.Begin`으로 한 번만 셈. 에이전트는 `max_tokens_per_run` 전부를 같은 실행 ID로 예약하고 정산 |
| 실행 자리 | 큐 `agent`와 호스트의 `AGENT_MAX_CONCURRENT`. 정의의 `max_concurrency`는 자기 큐와 `agent` 큐의 합에 모두 들어감. `agent.run`처럼 [자리](rt-slots.md)는 아직 받지 않음 |
| 시간 | `agent.Options`와 정의의 `timeout`. 활동마다 따로 재므로 세 번을 더하면 `timeout`보다 길 수 있고, 전체는 `deadline`이 막음. `timeout`은 30분 이하 |
| 기록 | `agent <CLI>` span. 실행 기록에는 처음부터 다시 돈 처리기의 것과 에이전트의 [토큰과 비용](rt-record.md#단계의-비용)을 남김. 에이전트가 실패하면 처리기의 것은 첫 호출이 남긴 것 |
| 취소 | 에이전트 활동에 닿고 CLI가 끝나기를 기다림 |

어긋난 처리기

- 일을 맡기고 `ErrDelegated`로 끝나지 않음, 둘을 맡김, 다시 불렸을 때 다른 일을 맡기거나 맡기지 않음: `handler_delegate`. `Prompt`에 시각이나 난수를 넣은 처리기가 여기 걸림
- 답이 필요 없어진 처리기는 `handler.Discard`로 버렸음을 알림. 부르지 않으면 답을 빠뜨린 것이라 `handler_delegate`. 버린 실행도 `agent_sandbox`를 적음
- 답을 받고 `body_origins`에 `agent_sandbox`가 없음: `handler_output`. 빠지면 [쓰기 제안의 정책 승인](rt-task.md)과 방 게시의 판정이 에이전트가 쓴 글인 줄 모름
- 글 64KiB, 형식 16KiB, 답 64KiB 이하. 모두 이력에 남는 값이고 측정값이 아님

남은 한계

- 에이전트를 쓴 처리기의 Slack 답은 방에 올라가지 않고 요청자에게만 감. 도구가 돌려준 객체를 모르기 때문이고, 계약은 [제안](rt-agent.md#도구가-돌려준-객체-제안)만 있음
- 다시 부를 때 처리기가 앞에서 한 조회를 한 번 더 함. 그 사이에 바뀐 값이 `Prompt`에 들어가면 `handler_delegate`로 끝나고 에이전트가 쓴 토큰은 돌아오지 않음

## 처리기를 더하는 순서

1. `Handler`를 구현한 패키지를 만듦. 본보기는 `handler/example`
2. `cmd/worker/handlers.go`의 `handlers`에 `entry` 이름으로 한 줄을 더함
3. 정의를 `kind: handler`, `entry: <이름>`으로 등록

- 이름이 겹치면 컴파일되지 않음
- 켜진 정의의 `entry`가 `handlers`에 없으면 워커가 시작하지 않음. `TestHandlers_CoverDefinitions`가 `bots/`를 같은 코드로 읽어 병합 전에 CI에서 실패함
- 꺼진 정의는 확인하지 않음. 처리기보다 정의를 먼저 등록해 둘 수 있음

## 워크플로가 부르는 방법

```go
ctx = workflow.WithActivityOptions(ctx, handler.Options(t))
err := workflow.ExecuteActivity(ctx, handler.ActivityName, t).Get(ctx, &result) // t는 task.Task, result는 handler.Result
```

- 큐를 정하지 않아 워크플로의 큐에서 실행됨
- `StartToCloseTimeout`은 `budget.timeout_seconds` + 1분, heartbeat 상한 30초, 최대 3회 시도
- `Result.Job`이 있으면 출력이 없음. [에이전트](#에이전트에-맡기기)를 부르고 `handler.ResumeName`으로 다시 부름. 옵션은 같음
- `Result.Proposals`는 정의의 `actions`와 대조하지 않은 값. 디스패처가 대조한 뒤에 [제출](rt-propose.md)
- 처리기가 도는 동안 활동이 10초마다 heartbeat를 보냄. 워커가 죽으면 30초 뒤 다른 워커가 받고, 워크플로의 취소가 처리기의 `ctx`에 닿음

## 워커 설정

`cmd/worker`는 큐 하나를 받고, 큐 이름이 받을 활동을 정함

| `WORKER_TASK_QUEUE` | 워커 | 더 필요한 설정 |
|---|---|---|
| `agent` | [에이전트 워커](rt-agent.md#워커-설정) | `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `AGENT_*`, `WORKER_DATABASE_PASSWORD_FILE`, `WORKER_BUDGET_FILE`, `PG*` |
| `kind: handler`나 `declarative` 정의가 쓰는 큐(`core`, `domain-<owner>`) | 처리기와 선언형 워커 | 켜진 선언형 정의가 있으면 [선언형 워커 설정](rt-decl.md#워커-설정) |
| 그 밖의 이름, 빈 값 | 시작하지 않음 | |

- 공통 필수 변수: `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`, `WORKER_TASK_QUEUE`, `BOTS_DIR`, `TEMPORAL_CODEC_KEYRING_FILE`. `record`가 아닌 큐는 `WORKER_BUILD_ID`도 필수. `WORKER_METRICS_ADDRESS`는 선택
- 한 프로세스에서 에이전트와 나머지를 함께 띄우지 않음. 함께 띄우면 처리기 호스트에도 bot-guard 런처와 정책이 필요하고, 샌드박스 호스트에서 처리기가 실행됨
- 고르는 변수를 따로 두지 않음. 큐가 이미 `kind`로 나뉘어 있어([이름 규칙](rt-queues.md#이름-규칙)) 변수가 둘이면 서로 어긋난 조합이 생김
- `external-<id>` 큐는 봇 저장소의 워커가 받음. 처리기 워커가 받으면 모르는 활동이라며 실패시키므로 거부함
- 꺼진 정의의 큐도 받음. 정의를 켜기 전에 워커를 띄워 둘 수 있음
- 동시 활동 상한은 그 큐를 쓰는 처리기와 선언형 정의의 `budget.max_concurrency` 합. 이 워커가 받지 않는 `kind`는 더하지 않음

## 실행 순서

1. `bot_id`와 `bot_version`이 시작할 때 읽은 정의와 같은지 확인
2. `deadline`이 지났으면 처리기를 부르지 않고 실패. `body_ref`가 있으면 [저장소에서 읽어](rt-claim.md#이벤트-본문) `body`에 채움. 읽지 못하면 처리기를 부르지 않음
3. 정의의 `timeout`과 `deadline`까지 남은 시간 중 짧은 쪽을 상한으로 처리기를 부름
4. 출력이 이 작업의 것이고(`task.CheckOutput`) `output.v1`에 맞는지 확인. 처리기는 작업의 사본을 받으므로 게시 대상을 고쳐도 이 비교를 통과하지 못함

## 오류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `handler_version` | 이 워커에 없는 봇이나 버전. 배포 중이면 다른 워커가 받음 | 2분 뒤 |
| `handler_task` | `body_ref` 본문인데 워커에 `CLAIM_S3_*` 설정이 없음 | 안 함 |
| `claim_read`, `claim_mismatch`, `claim_uri` | [본문을 읽지 못함](rt-claim.md#읽을-때-확인하는-것) | `claim_read`만 30초 뒤 |
| `handler_timeout` | `timeout`이나 `deadline`을 넘김. 늦게 나온 출력도 버림 | 안 함 |
| `handler_panic` | 처리기의 패닉. 위치는 워커 로그에 남음 | 안 함 |
| `handler_error` | 처리기가 돌려준 오류 | 함 |
| `handler_output` | 다른 대상, 지워진 표시, `output.v1` 위반 | 안 함 |
| `handler_delegate` | [에이전트에 맡기는 순서](#에이전트에-맡기기)를 어긴 처리기 | 안 함 |

- 패닉을 SDK에 맡기면 재시도 정책에 따라 같은 버그를 다시 실행함
- 오류 문구는 Temporal 이력에 남음. `data_scope: customer`인 실행은 패닉 값과 오류 문구 대신 종류만 이력과 로그에 남김
- `bot.execution_status`로 바꿀 때 `handler_timeout`은 `timeout`, 나머지는 `failure`([실행 기록](rt-record.md#속성))

## 예제 봇

- `handler/example/bots/pr-size`: `pull_request.opened`를 받아 그 PR에 바뀐 파일과 줄 수를 적음
- 처리기 `pr-size`는 운영 바이너리에도 들어 있음. 정의가 `bots/`에 없어 실행되지 않고, 배포 확인 환경에서 정의를 넣으면 실행됨
- `examples/bots/deploy-verify`에는 처리기를 붙이지 않음. 배포를 확인하지 않는 예제가 같은 이름으로 등록되면 `bots/deploy-verify`를 켰을 때 확인한 것처럼 끝남. 실제 처리기는 [`handler/deployverify`](rt-deployverify.md)이고 아직 등록하지 않음

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 등록되지 않은 처리기 거부 | `TestNew_UnregisteredHandler`, `TestHandlers_CoverDefinitions`(정의와 목록의 대조) |
| 모르는 봇·버전 거부 | `TestRun_UnknownBot` |
| 패닉을 실행 실패로 남기고 다시 시도하지 않음 | `TestRun_Failures`, `TestOptions`, `TestPanic_FailsRunOnce`(통합) |
| 시간 상한 | `TestRun_Timeout`, `TestRun_Failures`, `TestOptions`(서버의 상한이 더 긺) |
| 출력 대조와 스키마 검사 | `TestRun_Failures` |
| `customer` 실행의 값을 남기지 않음 | `TestRun_CustomerDetailIsNotRecorded` |
| 취소가 처리기에 닿음 | `TestRun_Heartbeats`, `TestCancel_ReachesHandler`(통합) |
| 취소한 워크플로가 처리기가 끝나기를 기다림 | `TestOptions` |
| 큐로 워커 고르기, 고른 워커의 설정만 요구 | `TestRun_MissingSettings`, `TestRun_PicksWorkerByQueue`(통합) |
| 처리기나 선언형 정의가 쓰지 않는 큐 거부, 동시 활동 상한 | `TestHandlerWorker_Queue`, `TestRegisterDeclarative_Settings` |
| 정의에 `agent`가 없으면 맡길 수 없음 | `TestDelegate_NeedsAgentInDefinition`, `TestDelegate_Kind`(에이전트 워커), `TestConditionalFields` |
| 맡긴 일과 답의 대조, 출처 표시 | `TestDelegate_Misuse`, `TestDiscard` |
| 처리기 → 에이전트 → 형식을 갖춘 답, 취소 | `TestRun_HandlerAsksAgentCLI`, `TestTask_HandlerDelegates`(통합), `TestTask_CancelReachesDelegatedAgent`(통합) |
| 관문 이벤트로 예제 봇 실행 | `TestExampleBot_FromGatewayEvent`(통합) |

## 남은 것

- 도구를 부르는 처리기가 `ReadOrigins`를 빠뜨리는 것을 막지 못함. 처리기가 [선언형](rt-decl.md)처럼 도구를 부르는 자리에서 출처를 남기면 막을 수 있음
- 정의를 시작할 때만 읽음. 정의가 바뀌면 워커를 다시 띄워야 함. 디스패처가 새 정의를 먼저 읽으면 그 사이의 작업은 2분 간격으로 세 번까지 기다림
- 현재 버전 정하기. 워커는 빌드 id를 가진 버전으로 폴링하고, 배포가 그 버전을 현재 버전으로 정하기 전에는 작업을 받지 못함([배포 중 실행 보호](rt-queues.md#배포-중-실행-보호))

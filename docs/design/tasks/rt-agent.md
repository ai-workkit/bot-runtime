# 샌드박스 에이전트 실행 활동

- 작업: `rt.agent.impl`(#27)
- 앞 계약: [작업 메시지 task.v1과 output.v1](rt-task.md), bot-guard의 [샌드박스 런처](https://github.com/ai-workkit/bot-guard/blob/main/docs/design/tasks/bg-11.md)와 [stdio MCP 서버](https://github.com/ai-workkit/bot-guard/blob/main/docs/design/v0.3-proxy.md), [하루·실행당 상한](rt-budget.md)
- 코드: `worker/agent/`, `cmd/worker/`

## 워크플로가 부르는 방법

```go
ctx = workflow.WithActivityOptions(ctx, agent.Options(t))
err := workflow.ExecuteActivity(ctx, agent.ActivityName, t).Get(ctx, &result) // t는 task.Task, result는 agent.Result
```

- `agent.Options`가 정하는 값: task queue `agent`, `StartToCloseTimeout`은 `budget.timeout_seconds`에 정리 시간 70초를 더한 값, heartbeat 상한 30초, 최대 3회 시도
- 활동을 부르기 전에 `budget.Begin`으로 실행을 셈. 세지 않은 실행은 `budget_invalid_call`로 막힘
- `agent.Result`는 출력(`output.v1`)과 [실행 기록](rt-record.md#단계의-비용)에 더할 단계. 실패한 실행의 단계는 오류의 details에 있음
- 전에는 결과가 `output.v1`이었음. `kind: agent`의 워크플로와 활동은 같은 큐라 [같은 빌드](rt-queues.md#배포-중-실행-보호)끼리만 만나 섞이지 않음. `agent.delegate`는 다른 큐에서 부르지만 필드가 하나 늘었을 뿐이라 앞뒤 빌드가 서로 읽음
- 출력의 `body_origins`에는 항상 `agent_sandbox`가 들어감
- 도구가 있는 정의의 Slack 답은 방에 올라가지 않고 요청자에게만 감. 샌드박스 안에서 무엇을 읽었는지 워커가 알 수 없음([근거](rt-publish.md#근거를-빠뜨린-답))

### 처리기가 맡긴 일

`agent.delegate`(`agent.DelegateName`)는 [처리기가 맡긴 일](rt-handler.md#에이전트에-맡기기) 하나를 실행함. 인자는 작업과 `handler.AgentJob`, 결과는 `handler.AgentAnswer`. 옵션과 아래의 규칙은 `agent.run`과 같고 다른 것은 셋뿐

| | `agent.run` | `agent.delegate` |
|---|---|---|
| 받는 정의 | `kind: agent` | `agent`가 있는 `kind: handler`. 서로의 정의는 `agent_version` |
| 표준 입력 | 정의의 프롬프트 + 이벤트 본문 | 처리기가 만든 글 그대로 |
| 답 | 글. `output.v1`로 만듦 | 처리기가 정한 JSON Schema에 맞는 JSON |

- 답의 형식을 CLI에 넘기고, 받은 답은 활동이 같은 스키마로 다시 검사함. CLI의 말을 믿지 않음
- 맞지 않는 답은 `agent_answer`. 토큰을 썼으므로 정산하고 다시 시도하지 않음
- 스키마의 `$ref`는 다른 문서를 읽지 않음. 검사기의 기본값은 `file` 주소의 파일을 읽어서 막음. 쓸 수 없는 스키마는 예산을 예약하기 전에 `agent_task`

## 실행 순서

1. 시작할 때 `botdef.Lint`로 정의를 읽고 켜진 정의 가운데 `agent`가 있는 것만 남김. 런처, 정책 파일, 넘길 환경 변수, 예산 DB와 단가 가운데 하나라도 없으면 워커가 시작하지 않음. 도구와 정책이 어긋나도 같음(아래 「도구」)
2. 작업의 `bot_id`와 `bot_version`이 읽은 정의와 같은지 확인
3. 정의에 도구가 있으면 도구 프록시의 목록이 정의와 같은지 확인
4. `max_tokens_per_run` 전부를 호출 하나로 예약(아래 「예산」)
5. 실행마다 빈 작업 디렉터리를 만들고 끝나면 지움
6. `bot-guard run --policy <정책 디렉터리>/<sandbox_policy>.toml -- <CLI>`를 새 프로세스 그룹으로 실행. 프롬프트는 표준 입력
7. 0.5초마다 프로세스 전체의 RSS 합을 재고 heartbeat를 보냄
8. CLI의 JSON 출력에서 답을 꺼내 `Task.NewOutput`으로 `output.v1`을 만들고, CLI가 알려 준 사용량으로 정산

## 도구

```text
샌드박스 안                                      샌드박스 밖
CLI ── stdio ──▶ bot-guard mcp ── srt 프록시 ──▶ bot-guard proxy ── 읽기 토큰 ──▶ 상류
                                                      ▲
워커 ── GET /v1/tools (목록 확인) ────────────────────┘
```

- 도구 프록시는 배포가 띄움. 활동은 띄우지 않고 토큰 파일의 위치도 모름. bot-guard는 프록시를 에이전트와 다른 OS 사용자로 띄우라고 정하는데, 워커가 띄우면 같은 사용자가 됨
- 프록시의 주소는 샌드박스 정책의 `network.domains`에 있는 `127.0.0.1:<포트>`. 환경 변수로 따로 받지 않아 정책과 어긋날 수 없음. 시작할 때 한 번 읽음
- 샌드박스 안의 에이전트는 MCP를 거치지 않고 프록시를 바로 부를 수 있음. CLI에 넘기는 목록이 아니라 프록시가 가진 도구가 에이전트의 권한. 그래서 프록시의 목록이 정의의 `tools`와 정확히 같을 때만 CLI를 띄움. 도구가 다른 정의는 프록시와 정책을 따로 둠

| 정의의 `tools` | 정책의 `127.0.0.1:<포트>` | 처리 |
|---|---|---|
| 있음 | 하나 | 실행마다 프록시의 목록을 받아 비교. 다르면 `agent_tool` |
| 있음 | 없음, 둘 이상 | 워커가 시작하지 않음 |
| 없음 | 있음 | 워커가 시작하지 않음 |

- 정책의 `filesystem.read`에 `AGENT_LAUNCHER`가 든 디렉터리도 적음. CLI가 샌드박스 안에서 같은 실행 파일로 `bot-guard mcp`를 띄움. 빠지면 도구 서버가 붙지 않아 실행이 실패
- 도구 서버 없이 나온 답은 결과로 쓰지 않음. Claude Code는 서버가 붙지 않아도 그대로 답하므로([문서](https://code.claude.com/docs/en/headless.md)) `system/init` 이벤트의 `mcp_servers`에서 `bot-guard`가 `connected`인지 봄. Codex는 `required=true`가 시작을 실패시킴
- 워커가 읽는 도구 목록은 프록시의 `calls_per_minute`에 들지 않음. 한 프록시를 함께 쓰는 실행들은 이 상한을 나눠 씀

## 예산

- 실행 전체를 [호출 하나로 예약](rt-budget.md#예약과-정산). 입력은 0, 출력 상한은 `max_tokens_per_run`. CLI 안의 모델 호출은 볼 수 없어 단계는 실행마다 하나로 셈
- 정의의 모델 가운데 첫째의 단가로 셈. `max_tokens_per_run` × 가장 비싼 단가가 `max_cost_per_run`이나 `max_cost_per_day`를 넘으면 시작하지 못함
- `max_tokens_per_run`은 캐시에서 읽은 토큰까지 합친 수. 에이전트는 모델을 부를 때마다 앞 대화를 다시 읽으므로 대화 길이보다 훨씬 큼
- CLI에는 토큰 상한을 넘기는 옵션이 없음. 도는 중에는 막지 못하고, 끝난 뒤 상한을 넘었으면 답을 버리고 `agent_budget`

| 실행의 결과 | 정산 |
|---|---|
| CLI가 사용량을 알려 줌. 오류 결과도 같음 | 그 값. Claude Code는 하위 에이전트까지 합친 `modelUsage`의 합, Codex는 마지막 `turn.completed`의 `usage` |
| 런처의 거부, 런처를 띄우지 못함 | 0 |
| 사용량이 없거나 0, 시간·메모리 상한, 취소, 워커 멈춤 | 예약한 만큼 쓴 것으로 남음 |

- 같은 사용량과 비용을 [실행 기록](rt-record.md#단계의-비용)에도 남김. 장부와 다르게 세는 경우도 거기 있음
- 사용량은 샌드박스 안의 CLI가 스스로 적은 값. 표준 출력에 쓸 수 있는 에이전트가 줄여 적는 것은 막지 못함
- 앞 시도가 토큰을 썼으면 다시 시도한 실행은 CLI를 띄우지 않고 끝남(`budget_exceeded`의 `run_tokens`나 `agent_budget`). 워커가 멈추거나 죽은 실행도 예약이 남아 있어 여기 해당

## 상한과 종료

| 상한 | 값 | 넘었을 때 |
|---|---|---|
| 실행 시간 | `budget.timeout_seconds`와 `deadline`까지 남은 시간 중 짧은 쪽 | 런처의 그룹에 SIGTERM, 10초 뒤 남은 그룹 전부에 SIGKILL |
| 메모리 | 실행 하나의 프로세스 전체 RSS 합. 기본 2GiB | 명령의 그룹에 바로 SIGKILL, 런처에 SIGTERM |
| 표준 출력 | 64MiB | 실행 실패 |

- 런처는 명령을 다른 프로세스 그룹에서 띄우고 SIGTERM을 받으면 5초 뒤 명령을 강제로 끝냄. 활동의 10초는 이 시간을 기다리는 값
- 런처가 SIGKILL로 죽으면 명령이 남음(bg-11 「확인 못 하는 것」). 마지막으로 본 자손의 그룹까지 끝내 정리
- 신호는 그룹을 만든 프로세스가 자손일 때만 그룹 전체에 보냄. 명령이 워커의 그룹으로 옮겨 가도 워커는 신호를 받지 않음
- 워커가 멈추면 같은 순서로 끝내고 `agent_stopping`을 돌려줌. `WorkerStopTimeout`은 20초

메모리 상한을 활동이 재는 이유

- `bot-guard run`에는 메모리 옵션이 없고, 런처는 `NODE_`로 시작하는 환경 변수를 정책에서 거부함
- `setrlimit`은 프로세스마다 적용돼([setrlimit(2)](https://man7.org/linux/man-pages/man2/setrlimit.2.html)) CLI가 띄운 자식을 합한 상한이 되지 않음
- 공유 페이지는 프로세스마다 세므로 합이 실제보다 큼. 스왑되거나 압축된 페이지는 RSS에 들어가지 않음(macOS에서 512MiB를 쓴 프로세스가 200MiB 안팎으로 보인 것을 확인). 0.5초 사이에 급히 늘면 상한을 넘은 뒤에 멈춤. 호스트 전체의 상한은 배포의 컨테이너 메모리 설정이 맡음
- 2GiB는 측정 전 시작값. 실제 분포는 #43에서 잼

## CLI

| `agent.cli` | 실행 인자 | 성공 조건 |
|---|---|---|
| `claude-code` | `claude --print --output-format json --bare --no-session-persistence --permission-mode bypassPermissions --model <이름> [--effort <강도>]` | `type`이 `result`, `is_error`가 `false`, `result`가 있음 |
| `claude-code`, 도구가 있을 때 | 위에서 `--output-format stream-json --verbose`로 바꾸고 끝에 `--mcp-config <bot-guard mcp 설정 JSON> --strict-mcp-config` | 위와 같고, 도구 서버가 붙었음 |
| `codex` | `codex exec --json --ephemeral --skip-git-repo-check --dangerously-bypass-approvals-and-sandbox --model <이름> [--config model_reasoning_effort="<강도>"] -` | 마지막 turn 이벤트가 `turn.completed`이고 `agent_message`가 있음 |
| `codex`, 도구가 있을 때 | 위의 `-` 앞에 `--ignore-user-config`와 `--config mcp_servers.bot-guard.<키>=<값>`(`command`, `args`, `enabled_tools`, `env_vars=["HTTP_PROXY"]`, `required=true`) | 위와 같음 |

답의 형식을 넘길 때([처리기가 맡긴 일](#처리기가-맡긴-일)) 더하는 것

| `agent.cli` | 인자 | 답 |
|---|---|---|
| `claude-code` | `--json-schema <스키마>` | `result` 이벤트의 `structured_output`. 없으면 `agent_output`([문서](https://code.claude.com/docs/en/headless)) |
| `codex` | `--output-schema <실행 디렉터리의 파일>` | 마지막 `agent_message`의 글([문서](https://developers.openai.com/codex/noninteractive)) |

- 실제 CLI로 확인하지 못한 것: Claude Code 문서는 `--json-schema`를 `--output-format json`과 쓰는 예만 있음. 도구가 있는 정의는 `stream-json`을 쓰므로 거기에도 `structured_output`이 나오는지 켜기 전에 확인해야 함. Codex 문서에는 `--json`과 함께 쓸 때 답이 나오는 자리가 없음. 다르게 나오면 답을 쓰지 않고 실패함

- CLI의 권한 확인을 끔. 답할 사람이 없고, 파일·네트워크 권한은 bot-guard 정책이 정함. Codex는 자체 샌드박스도 끔. 이 옵션의 도움말이 정한 용도가 바깥에서 격리한 환경
- `--bare`는 작업 디렉터리와 홈의 훅, MCP 서버, `CLAUDE.md`를 읽지 않음. 명령줄의 `--mcp-config`로 넘긴 서버만 붙음. 인증은 `ANTHROPIC_API_KEY`([문서](https://code.claude.com/docs/en/headless))
- 이벤트 본문은 줄바꿈을 없앤 JSON 한 줄로 프롬프트 뒤에 붙이고 자료라고 적음. 모델에게 주는 안내이고 강제는 샌드박스와 승인이 함

## 오류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `agent_refused` | 런처가 없거나 거부함. CLI는 실행되지 않음 | 안 함 |
| `agent_timeout` | 시간 상한이나 `deadline`을 넘김 | 안 함 |
| `agent_memory` | 메모리 상한을 넘김 | 안 함 |
| `agent_exit` | CLI의 종료 코드가 0이 아님 | 안 함 |
| `agent_output` | 성공 조건에 맞지 않는 출력, `output.v1` 위반 | 안 함 |
| `agent_answer` | 처리기가 맡긴 일의 답이 정한 형식에 맞지 않음, 64KiB를 넘음 | 안 함 |
| `agent_task` | `body_ref` 본문인데 워커에 `CLAIM_S3_*` 설정이 없음, 처리기가 정한 답의 형식이 JSON Schema가 아님 | 안 함 |
| `claim_read`, `claim_mismatch`, `claim_uri` | [본문을 읽지 못함](rt-claim.md#읽을-때-확인하는-것). CLI를 띄우지 않음 | `claim_read`만 30초 뒤 |
| `agent_tool` | 도구 프록시의 목록이 정의와 다름, CLI에 도구 서버가 붙지 않음 | 안 함. 프록시에 닿지 못한 때만 함 |
| `agent_budget` | 토큰 상한을 넘긴 답, 앞 시도가 토큰을 쓴 실행 | 안 함 |
| `agent_budget_store` | DB 오류로 예약하지 못해 CLI를 띄우지 않음 | 함 |
| `budget_exceeded`, `budget_price_missing`, `budget_invalid_call` | [예산](rt-budget.md#상한)의 오류 종류 그대로. CLI를 띄우지 않음 | 안 함 |
| `agent_internal` | 실행 디렉터리나 프로세스 조회 실패 | 안 함 |
| `agent_version` | 이 워커에 없는 봇이나 버전. 배포 중이면 다른 워커가 받음 | 함 |
| `agent_stopping` | 워커가 멈추는 중 | 함. CLI가 돌던 실행은 예약이 남아 있어 다음 시도가 `budget_exceeded`로 끝남 |

- 토큰을 쓴 뒤의 실패는 다시 시도하지 않음. 다시 하면 `max_tokens_per_run`을 넘김
- 오류 문구에는 CLI가 쓴 글을 넣지 않음. `data_scope: internal` 실행만 워커 로그에 출력의 끝 2KiB를 남김

## span

- 작업의 `traceparent` 아래 `agent <CLI>` span 하나
- 속성: `bot.id`, `bot.version`, `bot.latency_ms`(실행 시간), `bot.agent.max_rss_bytes`(0.5초마다 잰 RSS 합의 최댓값). 실패하면 상태에 오류 종류
- 토큰과 비용은 이 span이 아니라 실행 기록의 단계에 있음
- `bot.agent.max_rss_bytes`는 bot-record의 `schema/bot-record.yaml`에 없는 이름

## 워커 설정

`cmd/worker`는 `WORKER_TASK_QUEUE`가 `agent`일 때만 이 활동을 받음. 다른 큐면 [처리기 워커](rt-handler.md#워커-설정)로 뜨고 아래의 `OTEL_*`, `AGENT_*`를 읽지 않음

| 환경 변수 | 필수 | 뜻 |
|---|---|---|
| `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE` | 예 | Temporal 접속 |
| `TEMPORAL_CODEC_KEYRING_FILE` | 예 | 페이로드 암호화 키 파일([계약](rt-codec.md)). 없거나 잘못되면 시작하지 않음 |
| `WORKER_TASK_QUEUE` | 예 | `agent` |
| `WORKER_BUILD_ID` | 예 | 워커 이미지를 만든 커밋([배포 중 실행 보호](rt-queues.md#배포-중-실행-보호)) |
| `WORKER_METRICS_ADDRESS` | 아니요 | SDK 지표를 낼 주소. 기본 `0.0.0.0:9090` |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | 예 | span을 보낼 전체 주소(`/v1/traces`까지) |
| `LANGFUSE_TRACING_ENVIRONMENT` | 아니요 | [Langfuse의 환경 이름](rt-record.md#langfuse의-환경-이름) |
| `BOTS_DIR` | 예 | 정의 디렉터리들의 상위 디렉터리 |
| `AGENT_LAUNCHER` | 예 | `bot-guard` 실행 파일의 절대 경로. `PATH`에서 찾지 않음 |
| `AGENT_POLICY_DIR` | 예 | `<sandbox_policy>.toml`이 있는 디렉터리. 도구 프록시의 주소도 여기서 읽음 |
| `WORKER_DATABASE_PASSWORD_FILE`, `PG*` | 예 | 예산 표가 있는 DB. 정책의 `read`와 `write` 밖에 둠 |
| `WORKER_BUDGET_FILE` | 예 | 단가와 상한의 [예산 설정](rt-budget.md#설정-파일). 워크플로 워커와 같은 파일 |
| `CLAIM_S3_*` | 아니요 | 128KiB를 넘는 본문을 읽는 [저장소 설정](rt-claim.md#설정). 정책의 `read`와 `write` 밖에 둠 |
| `AGENT_WORK_DIR` | 예 | 실행 디렉터리를 만드는 곳. 정책의 `read`나 `write` 안 |
| `AGENT_PASS_ENV` | 아니요 | 런처에 넘길 환경 변수 이름. 쉼표로 나눔. 정책의 `env.pass`에 있는 이름만 적음 |
| `AGENT_MEMORY_LIMIT_BYTES` | 아니요 | 기본 2147483648 |
| `AGENT_MAX_CONCURRENT` | 아니요 | 기본 1. 워커 메모리는 이 값 × 메모리 상한보다 커야 함. `agent` 큐 정의의 `budget.max_concurrency` 합보다 크면 그 합을 씀 |

- 런처에는 `HOME`과 `AGENT_PASS_ENV`에 적은 변수만 넘김. macOS의 런처는 정책에 없는 비밀 이름이 있으면 거부함
- `kind: agent`이거나 `agent`가 있는 처리기 정의가 하나도 없으면 시작하지 않음. 꺼진 정의도 셈
- 정의는 시작할 때 한 번 읽음. 디스패처는 바뀐 정의를 30초 안에 다시 읽으므로([계약](rt-route.md)) 정의를 배포하면 워커도 다시 띄워야 함. 그 전의 새 버전 작업은 `agent_version`으로 실패
- 같은 정책을 쓰는 실행은 `write` 디렉터리를 함께 봄. 실행 사이의 파일 격리는 정책이 실행별 경로를 받을 수 있을 때 가능

## 도구가 돌려준 객체 (제안)

에이전트의 답을 방에 올리거나 근거로 적으려면 도구가 이 실행에 돌려준 객체를 알아야 함. 아래는 bot-guard에 제안하는 계약이고 정해지지 않았음. 코드는 없음

샌드박스 밖에서만 알 수 있음. CLI의 표준 출력과 요청에 적은 실행 ID는 에이전트가 고칠 수 있음. 지금 프록시는 배포가 하나 띄워 여러 실행이 함께 쓰므로 호출이 어느 실행의 것인지도 모름([bot-guard 「호출자별 상한」](https://github.com/ai-workkit/bot-guard/blob/main/docs/design/v0.3-proxy.md#호출자별-상한))

| 항목 | 제안 | 이유 |
|---|---|---|
| 실행의 구분 | 실행마다 프록시 하나. 포트와 정책도 실행마다 | bot-guard가 호출자별 상한에서 정한 방법과 같음. 요청 형식이 바뀌지 않음 |
| 띄우는 쪽 | 에이전트와 다른 OS 사용자로 도는 띄우기 전용 프로세스. 워커는 시작과 끝만 부탁 | 워커가 띄우면 프록시의 토큰 파일을 에이전트와 같은 사용자가 읽을 수 있음 |
| 객체를 뽑는 곳 | 프록시. 도구마다 응답에서 id를 읽는 법을 허용 표 옆의 코드에 둠 | 본문을 다 보는 샌드박스 밖의 코드는 프록시뿐. 규칙은 [선언형](rt-publish.md#근거를-빠뜨린-답)과 같게 `issue:<node_id>`, `pr:<저장소 node_id>#<번호>`, `objects[].id`, `results[].id` |
| 알리는 길 | 프록시의 표준 오류가 아니라 샌드박스가 닿지 않는 파일이나 유닉스 소켓. 실행이 끝난 뒤 한 번 읽음 | HTTP로 내주면 에이전트도 읽고, 끝나기 전에 읽으면 빠진 호출이 생김 |

```json
{"v": 1, "calls": 3, "complete": true, "objects": [{"id": "issue:I_example", "tool": "read_issue"}]}
```

- `complete`는 본문을 돌려준 호출 모두에서 객체를 읽었을 때만 `true`. 잘린 본문, id를 읽는 법이 없는 도구, 100개(`evidence_refs`의 상한)를 넘은 객체가 하나라도 있으면 `false`
- 본문을 돌려주지 않은 호출은 세기만 함
- 파일이 없거나 읽지 못하거나 모르는 `v`면 `complete: false`와 같음. 지금처럼 요청자에게만 보냄
- 이름과 주소는 넣지 않음. 카드에 적을 이름은 받는 쪽이 id로 온톨로지에서 읽음. work-bot의 `Result.Objects`는 이름과 주소를 함께 받으므로 id만으로 채울 수 있는지 work-bot과 정해야 함
- 받는 쪽: `agent.run`은 `evidence_refs`와 `evidence_complete`로, `agent.delegate`는 `AgentAnswer`에 필드를 더해 처리기로 넘김. 처리기가 적은 `evidence_complete`를 게시기가 믿지 않는 규칙은 그대로라, 워크플로가 목록을 따로 넘기는 길도 함께 정해야 함

먼저 정할 것: 실행마다 프록시를 띄우는 프로세스를 어느 저장소가 갖는지, 그 프로세스가 갖는 토큰. 「권한 경계」 표에 줄이 하나 늘어 사람의 승인이 필요함

## 남은 연결

| 일 | 이슈 |
|---|---|
| 온톨로지 저장된 질의 도구. 실행별 [워크로드 토큰](rt-wltoken.md#샌드박스와-토큰)이 필요해 프록시를 실행마다 띄워야 함. 샌드박스 정책의 프록시 포트가 고정이고 프록시를 에이전트와 다른 OS 사용자로 띄워야 해 [선언형의 방식](rt-decl.md#온톨로지-저장된-질의)을 그대로 쓰지 못함. 지금은 이런 정의가 있으면 시작하지 않음 | 없음 |
| 실제 CLI와 모델로 도구를 부르고 정산하는 확인 | 없음 |
| [실행 기록](rt-record.md)에 넣을 토큰 사용량과 비용 | 없음 |

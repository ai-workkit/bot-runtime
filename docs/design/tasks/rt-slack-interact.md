# Slack 버튼 수신과 승인 전달

- 작업: `rt.slack-interact.impl`(#33)
- 앞 계약: [Slack Socket Mode 수신](rt-slack-socket.md), [출력 검사와 게시](rt-publish.md), [event.v1과 inbox](rt-inbox.md), [중복 키](rt-dedupe.md), [승인 게이트 API](https://github.com/ai-workkit/bot-approval/blob/main/docs/gate-api.md)
- 코드: `gateway/slack/interactive.go`(버튼 분류, 기록 버튼), `gateway/slack/approvalgate/`(승인 게이트 호출). 설정은 `cmd/gateway/slack.go`, 연결 자리는 `gateway/slack/conn.go`
- 결과 보이기: `publish/reply/`(관문과 게시기가 함께 쓰는 `button_reply` 표), `publish/button.go`(글과 전송), `migrations/0013_button_reply.sql`

## 버튼이 가는 곳

`interactive` envelope의 `payload.type`이 `block_actions`이고 `actions`가 하나일 때만 `action_id`로 나눔

| `action_id` | 가는 곳 | ack |
|---|---|---|
| `approval.approve`, `approval.reject` | 승인 게이트 `POST /v1/interactions`. inbox에는 넣지 않음 | 게이트가 누른 결정을 반영했다고 답한 뒤 |
| `GATEWAY_SLACK_RECORD_ACTIONS`에 적은 것 | event.v1로 inbox | 커밋된 뒤 |
| 그 밖 | 없음 | 안 함 |

- `view_submission` 같은 다른 상호작용, `actions`가 없거나 둘 이상인 payload도 어디에도 보내지 않고 ack하지 않음
- 승인 버튼의 이름은 bot-approval의 `card` 패키지에서 가져옴. 기록 버튼의 이름은 정의의 `button.action_ids`와 같은 형식(`^[a-z][a-z0-9_]{0,63}$`)이라 승인 버튼을 기록 버튼으로 적으면 시작하지 않음
- 버튼마다 span 하나와 결과를 남김. 승인 버튼을 넘긴 것은 `forwarded`, ack하지 않은 버튼은 `error`([수신 기록](rt-gw-record.md#결과))
- 어느 앱에서 온 승인 버튼인지는 관문이 보지 않음. 게이트가 `api_app_id`를 승인 앱과 비교해 403 `wrong_app`으로 거부
- 링크 버튼도 누르면 `block_actions`가 옴. 게시기가 `action_id`를 붙인 버튼은 모두 목록에 있어야 함

## 승인 전달

- 본문은 받은 `payload` 바이트 그대로. 누른 사람은 게이트가 `payload.user.id`에서 읽음. 버튼 값이나 다른 필드의 사용자 ID는 쓰지 않음
- 서명은 bot-approval `reqauth`. 호출자 `runtime`
- 다시 시도하지 않음. 사람이 다시 누름

| 게이트의 답 | ack |
|---|---|
| 200 `recorded`, `signed`, `rejected` | 함 |
| 200 `refused`, `duplicate_click` | 함. 그 사람의 승인이 이미 기록돼 있음 |
| 200 `refused`의 나머지(`self_approval`, `rejected`, `already_executed` 등), `failed` | 안 함 |
| 200인데 읽을 수 없거나 모르는 `outcome` | 안 함 |
| 200이 아닌 응답, 리다이렉트, 연결 실패, 2초 초과 | 안 함 |

- 거부와 실패를 ack하지 않는 이유: ack만 보내면 누른 사람에게 아무것도 보이지 않고, 3초 안에 ack하지 않으면 Slack이 오류를 보여 줌([Slack 문서](https://docs.slack.dev/interactivity/handling-user-interaction)). 이유는 [게시기가 따로 보냄](#누른-사람에게-보이는-결과). 게시기가 멈춰도 오류는 보여야 해서 이 규칙을 그대로 둠
- `already_executed`를 성공으로 보지 않는 이유: 거절 버튼에도 나오고, 게이트가 커밋 응답을 잃은 제안도 이 코드로 끝나 새 제안이 필요함

### 시간

- 게이트를 2초까지 기다림. ack 쓰기 1초와 합쳐 Slack의 3초를 넘지 않음
- 게이트는 관문이 끊어도 10초까지 처리를 마침. 오류가 보였지만 승인은 반영됐을 수 있음. 다시 누르면 `duplicate_click`(ack)이나 `already_executed`(오류, 관문 로그에 코드)

### 누른 사람에게 보이는 결과

관문이 게이트의 답을 `button_reply`에 넣고, 게시기가 1초마다 읽어 payload의 `response_url`로 누른 사람에게만 보이는 글을 보냄

- 관문은 ack를 보냈거나 보내지 않기로 한 뒤에 넣음. 기한은 게이트를 기다린 시간과 따로 잡음. 넣지 못해도 ack와 승인은 바뀌지 않고 로그만 남음
- 넣는 값은 `response_url`과 게이트의 `outcome`, `code`, `approvals`, `required`. 200으로 답하지 않았으면 `code`만, 답이 없거나 읽지 못했으면 모두 빈 값
- 글은 `outcome`과 `code`마다 코드에 적은 것. 게이트나 payload의 글자를 옮기지 않음. 모르는 값은 `승인 게이트의 답을 읽지 못함`
- 카드는 바꾸지 않음(`replace_original: false`)
- 기록 버튼, 모르는 버튼, 게이트 설정이 없는 관문의 버튼은 넘기지 않음

`response_url`은 이 주소를 아는 누구나 30분 동안 5번까지 그 자리에 글을 올릴 수 있는 값

- `https://hooks.slack.com/actions/` 뒤에 글자, 숫자, `_`, `-`, `/`만 있는 주소만 받음. 관문이 넣기 전, 표의 `CHECK`, 게시기가 보내기 전에 모두 확인. 수신 웹훅(`/services/`), 포트, 사용자 정보, 질의, `..`은 거부
- 게시기는 토큰을 붙이지 않고 리다이렉트를 따라가지 않음
- 관문은 행을 넣기만 하고 읽지 못함. 관문과 게시기의 로그와 오류에 주소를 적지 않음
- 보낸 행은 지움. 30분이 지난 행은 게시기가 보내지 않고 지우며 로그에 수를 남김. 게시기가 멈춘 동안에는 남아 있지만 주소는 이미 만료됨

| 보내기의 결과 | 행 |
|---|---|
| 2xx | 지움 |
| 연결하지 못함, 속도 제한, 401 | 남겨 1초 뒤 다시 보냄 |
| 그 밖의 4xx, 리다이렉트 | 지우고 로그 |
| 5xx, 응답 끊김 | 보냈는지 모름. 지우고 로그. 같은 글을 두 번 보이지 않음 |

- 보내는 동안 행을 지운 트랜잭션을 열어 둠. 게시기가 여럿이어도 하나만 보냄. 보낸 뒤 커밋 전에 죽으면 한 번 더 보냄
- 1초와 한 번에 100개는 설계 값이고 측정값이 아님

### 같은 키로 하는 다른 일

관문은 승인 게이트의 `runtime` 키로 승인 문서도 읽어 게시기에 넘김. 계약은 [승인 문서를 받는 길](rt-publish.md#승인-문서를-받는-길)

- 부르는 것은 `GET /v1/approvals/{id}/envelope` 하나. 버튼의 `POST /v1/interactions`와 클라이언트를 나눔
- 승인 게이트 설정이 있으면 Slack 앱이 없는 관문도 읽음

### 연결

- `https`만 받음. 루프백 주소만 `http` 허용. 사내 CA는 `GATEWAY_APPROVAL_CA_FILE`
- 내부 서비스라 `HTTPS_PROXY`를 거치지 않고 `EGRESS_ALLOW`에도 적지 않음
- 사내 서비스용 HTTP 클라이언트는 `internal/signedhttp`에만 있음. 게시기의 온톨로지 호출도 같이 씀. [`netout` 밖에서 클라이언트를 만드는 것을 막는 검사](rt-egress.md)에서 이 폴더가 예외(`netout/usage_test.go`의 `internalOnly`). `gateway/slack`은 `slack.com`을 부르므로 계속 검사함
- 이 패키지는 클라이언트를 밖에 내주지 않고 설정한 주소로만 보냄
- 리다이렉트를 따라가지 않음. 서명한 요청이 다른 주소로 감
- 주소를 비우면 승인 버튼을 ack하지 않고 `승인 게이트 설정이 없음` 로그를 남김

## 기록 버튼의 event.v1

| 필드 | 값 |
|---|---|
| `source`, `body_origin` | `slack`, `slack_event`. 스키마는 바꾸지 않음 |
| `type` | `block_actions.<action_id>` |
| `app` | `payload.api_app_id` |
| `tenant` | `payload.team.id`. 조직에 설치한 앱은 `team`이 null이라 `payload.user.team_id` |
| `dedupe_key` | `<api_app_id>:<팀>:<user.id>:<action_id>:<action_ts>`. 상호작용에는 `event_id`가 없음 |
| `body` | `payload` 그대로 |

- `api_app_id`, 팀, `user.id`, `action_ts` 가운데 하나라도 비면 저장하지 않고 ack하지 않음
- 크기 상한을 넘거나 `jsonb`가 거부한 본문은 다른 이벤트처럼 거절로 기록하고 ack
- 본문에 `response_url`이 들어 있음. 이 주소를 아는 쪽은 받은 때부터 30분 동안 5번까지 그 자리에 글을 올릴 수 있음. 이 값을 쓰는 것은 게시기뿐이고 관문은 로그에 남기지 않음. 기록 버튼의 `response_url`은 아직 쓰는 곳이 없고, 디스패처가 [작업을 만들 때 뺌](rt-task.md#버튼-이벤트)

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 모르는 `action_id` 거부 | `TestInteractive_RejectsUnknown` |
| 게이트 실패를 ack하지 않음 | `TestInteractive_AcksOnlyAppliedDecision`, `TestInteractive_GateUnreachable`, `TestInteractive_ApprovalWithoutGate` |
| 게이트 기한 2초 | `TestInteractive_GateDeadline` |
| 게이트가 답하기 전 ack 금지, payload를 고치지 않음 | `TestInteractive_ApprovalGoesToGate` |
| 결과를 넘기는 일이 ack를 바꾸거나 늦추지 않음, 로그에 주소를 남기지 않음 | `TestInteractive_Replies` |
| Slack의 버튼 응답 주소로만 보냄 | `TestCheckURL`, `TestStore_URL`(통합)(`publish/reply`), `TestReplier_Failures`(`publish`) |
| 토큰과 리다이렉트를 쓰지 않음, 누른 사람에게만 보임, 모르는 값을 옮기지 않음 | `TestReplier`, `TestReplier_Failures` |
| 게이트 문서의 답마다 글이 있음 | `TestButtonText_EveryCode` |
| 한 번만 보냄, 다시 보낼 것만 남김, 만료된 주소를 지움 | `TestStore`, `TestStore_OneSends`(통합) |
| 저장 전 ack 금지 | `TestInteractive_RecordNotAckedWithoutPut` |
| 승인 버튼은 게이트로만, 기록 버튼은 inbox로만 | `TestInteractive_ApprovalGoesToGate`, `TestInteractive_RecordGoesToInbox`, `TestRun_SlackButtons` |
| 인증서 확인, 리다이렉트를 따르지 않음 | `TestInteractive_GateConnection`(`approvalgate`) |
| 프록시를 쓰지 않음 | `TestNew_WithoutProxy`(`internal/signedhttp`) |
| 게이트 밖을 부르는 코드는 `netout`의 클라이언트만 씀 | `TestExternalClientsComeFromThisPackage`(`netout`) |
| 평문 주소, 빈 키, 잘못된 버튼 이름 | `TestNewInteractive_Rejects`, `TestLoadConfig_SlackInteractive` |

- `TestRun_SlackButtons`와 (통합)이라고 적은 테스트는 실제 Postgres를 쓰고 `make itest`가 실행

## 남은 것

- 승인 뒤 실행 결과로 카드를 고치는 일. 지금 보이는 것은 버튼을 누른 때의 답까지
- 기록 버튼을 누른 사람에게 받았다고 알리는 일. 지금은 Slack이 오류를 보이지 않는 것이 전부임
- 봇의 글에 기록 버튼을 붙이는 일. `output.v1`에 버튼 자리가 없음([ops-board 처리기](rt-opsboard.md#아직-켤-수-없는-까닭))
- `approval-gate`는 TLS를 직접 받지 않음. 다른 호스트에 두면 앞에 TLS를 푸는 프록시가 필요. bot-deploy
- 실제 Slack 앱으로 확인(#6). ack하지 않은 `interactive` envelope을 Slack이 다시 보내는지, Socket Mode에서도 3초 뒤 오류가 보이는지는 문서에 없음

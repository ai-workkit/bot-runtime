# ops-board 처리기

- 이슈: #39. 앞 계약: [처리기](rt-handler.md), [예약](rt-schedule.md), [버튼 수신](rt-slack-interact.md), [작업](rt-task.md), ops-board의 [v0.2 계약](https://github.com/ai-workkit/ops-board/blob/main/docs/design/v0.2.md)
- 코드: `handler/opsboard/`. 판정, 알림 상태, 카드 자료는 ops-board의 패키지가 만들고, 여기서는 입력과 글, 기록만 이음

## 트리거마다 하는 일

| 트리거 | 하는 일 | 글 |
|---|---|---|
| 예약 `burn` | SLO를 판정하고 새로 낼 알림의 카드를 만듦 | `post_to`의 방에 카드 3개까지. 새 알림이 없으면 없음 |
| 버튼 `alert_needed`(봐야 했음), `alert_not_needed`(안 봐도 됐음) | 누른 사람의 표를 남김. 다시 누르면 마지막 값 | 없음 |
| 그 밖 | 실패 | 없음 |

- 버튼 값은 `<알림 지문>/<발생 번호>`. 없는 발생이면 실패하고 표를 남기지 않음
- 표에는 Slack 사용자 id 대신 `person:<해시 32자>`를 둠. 같은 사람은 같은 값. Slack 사용자 id를 아는 쪽은 맞춰 볼 수 있음
- 실행 기록에는 다른 봇처럼 누른 사람(`bot.on_behalf_of`)과 버튼 이름(`bot.task_key`)이 남아, 기록 저장소를 읽는 사람은 누가 무엇을 눌렀는지 알 수 있음
- 지표 조회가 하나라도 실패하면 알림 상태를 바꾸지 않고 실패. 자료가 없는 SLO가 있으면 `bot.execution_status`가 `undecidable`
- 음소거를 읽지 못하면 알림을 모두 냄

## 카드의 글자

- 숫자, 시각, 16진수 trace id와 규칙 파일의 값만 적음. ReplicaSet과 파드 이름, 대기 이유는 수만 적음
- 지표의 라벨은 밖에서 정해질 수 있는 글자임. 글에 넣으면 출처(`ReadOrigins`)를 적어야 하고, 출처가 도구인 예약 글은 개인 메시지로 보낼 요청자가 없어 게시기가 [거부함](rt-publish.md#방의-공개-범위)
- 게시기는 지표가 온톨로지의 객체가 아니라 방의 구성원이 볼 수 있는지 확인하지 못함. 방은 사람이 승인한 정의의 `post_to`가 정함

## 알림을 한 번만 냄

- 카드를 만든 뒤 `MarkNotified`로 남겨 다음 예약이 같은 발생을 다시 올리지 않음. 4번째부터는 남기지 않아 다음 예약에 나감
- 남긴 뒤 게시하기 전에 실패하면 그 알림은 다시 나가지 않음. 게시기의 실패는 실행 기록에 실패로 남지만, 워커가 남긴 직후 죽으면 다시 시도한 실행이 새 알림 없음으로 끝나 드러나지 않음
- 고치려면 알림 저장소에 실행 id를 함께 두어 같은 실행이 같은 카드를 다시 만들게 해야 함(ops-board)

## 아직 켤 수 없는 까닭

`cmd/worker/handlers.go`에 등록하지 않음. `bots/ops-board`를 켜면 워커가 시작하지 않고 CI의 `TestHandlers_CoverDefinitions`도 실패함

| 필요한 것 | 지금 |
|---|---|
| 카드에 붙는 투표 버튼 | `output.v1`에 버튼 자리가 없고 게시기가 버튼을 올리지 못함. 승인 카드만 버튼이 있음 |
| 알림 저장소(`Config.AlertsDB`) | SQLite 파일 하나. 처리기 워커는 여러 개가 돌고 디스크를 함께 쓰지 않아 둘 곳이 정해지지 않음 |
| Prometheus, Tempo, Alertmanager의 주소와 읽기 토큰, 규칙 파일 | 워커 설정에 없음. 워커가 새 자격을 갖는 일이라 README 「권한 경계」 표를 바꾸는 사람의 리뷰가 필요함 |
| 정의 | 지금 있는 `collect-hourly`, `slow-candidates-daily`는 잇지 않음. 아래처럼 바꿔야 함 |

정의에 더할 것. 모양은 `handler/opsboard/testdata/bots/ops-board/bot.yaml`

- 예약 `burn`과 `post_to`(`notify` 앱), `button` 트리거, `output.publish: origin`
- `max_chars`는 카드 3개가 들어가게 4,000 이상, `max_runs_per_day`는 매분 실행이면 1,440보다 크게
- 관문의 `GATEWAY_SLACK_RECORD_ACTIONS`에 버튼 이름 둘. 없으면 관문이 버튼을 거부함

## 확인한 것과 못 한 것

- 확인: 예약 실행 두 번에 카드 하나, 같은 버튼 이벤트 두 번에 작업과 표 하나. 실제 Postgres와 Temporal Schedule, 가짜 Slack과 Prometheus. `TestOpsBoard_ScheduleToCardAndButtonToVote`
- 확인: 음소거, 해소 뒤 다시 울림, 조회 실패, 자료 없음, 카드 4개. `go test ./handler/opsboard`
- 못 함: 관문의 Socket Mode부터 잇는 것, 실제 Slack 앱의 버튼, 실제 Prometheus와 Tempo
- 못 함: 표를 bot-record의 Score로 내는 것과 `mute_alert`, `create_issue`, `block_ip` 제안
- 못 함: 두 버튼을 잇달아 누른 작업이 순서대로 처리되는지. 거꾸로 처리되면 먼저 누른 값이 남음

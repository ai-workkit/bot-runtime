# work-bot 처리기

- 이슈: #37. 앞 계약: [처리기](rt-handler.md), [게시](rt-publish.md), work-bot의 [v0.1 계약](https://github.com/ai-workkit/work-bot/blob/main/docs/design/v0.1.md)
- 코드: `handler/workbot/`. 분기와 답 카드는 work-bot의 `bot.Handle`이 만들고, 여기서는 입력과 출력, 이슈 조회만 이음

## 하는 일

1. `task.v1`의 본문(Slack `event_callback`)을 `slackevent.Parse`로 읽음. `app_mention`이 아니면 실패
2. 부른 뒤에 다른 사람이 답한 스레드면 빈 본문을 냄. 게시하지 않음
3. work-bot에 든 규칙(`route/rules.yaml`)으로 나눔. 모델을 부르지 않음
4. 카드를 Slack 글로 바꿔 `output.v1`에 넣음. 카드에 쓴 근거의 id는 `evidence_refs`로 넘김

| 분기 | 답 |
|---|---|
| 이슈 | 온톨로지에서 찾은 이슈의 제목, 상태, 라벨, 담당자가 있는지, 수집한 시각 |
| 위키 | 「위키 조회가 연결되지 않아 확인하지 못함」 |
| 되묻기, 규칙에 맞지 않은 글 | 되묻는 글 |

## 이슈 조회

- 저장된 질의 `board-issues`(도구 이름 `board_issues`)로 팀의 끝나지 않은 이슈를 받아 `key`가 `소유자/저장소#번호`인 것을 고름. 번호로 하나를 찾는 질의는 없음
- 없으면 「닫혔거나, PR이거나, 다른 팀의 저장소이거나, 볼 수 없는 이슈일 수 있음」으로 답함. 어느 쪽인지는 온톨로지도 알려 주지 않음
- 담당자의 id는 답에 적지 않음. 비었으면 못 한 것에 적음. 계정이 온톨로지의 사람과 이어지지 않아도 비어 있음
- 질의가 실패하거나 응답이 잘리면 「조회에 실패해 확인하지 못함」으로 답하고 `bot.execution_status`를 `undecidable`로 남김
- 프록시는 이슈를 찾을 때만 엶. 토큰이 실행마다 달라 작업을 넘겨 열고 다 쓰면 닫음

## 답이 올라가는 곳

- 온톨로지를 읽은 답은 `body_origins`에 `tool:board_issues`가 있어 요청자에게 개인 메시지로 가고 방에는 한 줄만 남음([근거를 빠뜨린 답](rt-publish.md#근거를-빠뜨린-답)). 처리기는 `evidence_complete`를 적어도 받지 않음
- 되묻는 글은 방에 올라감. 정의의 `tools`에 `board_issues`를 적으면 되묻는 글도 개인 메시지로 감

## 아직 켤 수 없는 까닭

`cmd/worker/handlers.go`에 등록하지 않음. `bots/work-bot`을 켜면 워커가 시작하지 않고 CI의 `TestHandlers_CoverDefinitions`도 실패함. 아래가 없는 채로 등록하면 켜진 봇이 질문마다 실패함

| 필요한 것 | 지금 |
|---|---|
| 스레드 읽기(`Config.Threads`) | 워커는 Slack 토큰을 갖지 않아 bot-guard 프록시를 거쳐야 함. 프록시의 허용 경로에 `conversations.replies`가 없고, 프록시에 줄 Slack 읽기 토큰도 정해지지 않음 |
| 질의 토큰(`Config.Queries`) | 토큰을 주는 프로세스가 없음([선언형과 같음](rt-decl.md#온톨로지-저장된-질의)) |
| 팀의 slug(`Config.Team`) | 정의의 `owner`가 온톨로지 팀의 slug와 같은지 확인하지 않음 |
| 정의의 `tools` | 비어 있음. 질의 토큰은 정의에 적은 질의만 허용함 |

## 확인한 것과 못 한 것

- 확인: 가짜 프록시로 답, 없는 이슈, 오래된 값, 실패, 잘린 응답. `go test ./handler/workbot`
- 확인: 정의의 사본을 켜고 inbox에 넣은 멘션 둘이 디스패처, 워크플로, 처리기, 게시기를 거쳐 답 하나씩이 됨. 실제 Postgres와 Temporal, 가짜 Slack과 온톨로지. `TestWorkBot_AnswersMentionOnce`
- 못 함: 관문의 Socket Mode부터 잇는 것, 실제 Slack과 온톨로지. 사내 워크스페이스 질문 1건
- 못 함: 이슈가 많은 팀에서 응답이 프록시의 `body_bytes`를 넘는지. 넘으면 조회에 실패한 답이 나감

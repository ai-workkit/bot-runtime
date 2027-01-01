# deploy-verify 처리기

- 이슈: #38. 앞 계약: [처리기](rt-handler.md), [작업](rt-task.md), [실행 기록](rt-record.md), deploy-check의 [v0.2 계약](https://github.com/ai-workkit/deploy-check/blob/main/docs/design/v0.2.md)
- 코드: `handler/deployverify/`. push 해석, 버전 비교, Job 실행은 deploy-check의 `deployverify`가 하고, 여기서는 작업과 결과의 모양만 바꿈

## 하는 일

1. 설정 저장소의 `push` 이벤트에서 규칙 파일에 있는 서비스의 버전이 바뀌었는지 봄
2. 바뀐 서비스마다 확인 Job을 하나씩 차례로 실행
3. 판정을 실행 기록에 남김. 글은 올리지 않음(정의가 `publish: none`)

| 런타임의 작업 | deploy-check의 작업 |
|---|---|
| `event_ref`(객체) | `event_ref`(문자열)에 `dedupe_key`를 넣음 |
| `input.body` | 이벤트 본문. 이벤트 저장소를 따로 읽지 않음 |
| `task_id` | Job 이름을 만드는 값. 다시 시도한 실행은 같은 이름의 Job을 씀 |
| 실행 상한과 `deadline` 중 이른 쪽 - 1분 | `deadline` |

- 저장소는 두 번 거름. 정의의 `repositories`와 규칙 파일의 `repositories`에 모두 있어야 함

## 상한보다 1분 먼저 멈춤

- 런타임은 상한을 넘긴 실행의 결과를 버림. 그때까지 끝난 서비스의 판정도 함께 없어짐
- 1분 먼저 멈추면 끝난 서비스는 판정이 남고 나머지는 `undecidable:cancelled`로 남음. 만든 Job을 지울 시간도 됨
- 워커가 멈추거나 워크플로가 취소되면 오류로 끝내 다른 워커가 다시 확인하게 둠
- 서비스 하나에 버전을 기다리는 5분과 확인 2분이 들 수 있음. 정의의 `timeout`이 15분이라 느린 서비스가 셋이면 마지막은 확인하지 못함

## 실행 기록

대상이 기대값에 실패한 실행도 `bot.execution_status`는 `success`. 판정하지 못한 서비스가 있으면 `undecidable`

| 속성 | 값 |
|---|---|
| `bot.deploy_check.passed`, `failed`, `undecidable` | 서비스 수 |
| `bot.deploy_check.results` | `<서비스>@<버전>=<판정>[:<이유>]`를 쉼표로 이음 |
| `bot.deploy_check.ignored` | 확인하지 않은 이유. 서비스마다면 `<서비스>=<이유>` |
| `bot.deploy_check.cleanup` | Job을 지우지 못했으면 `failed`. 이유는 워커 로그에 있음 |
| `bot.deploy_check.service`, `target_version`, `verdict` 등 | 확인한 서비스가 하나일 때만. `deploycheck` 명령의 기록과 같은 이름 |

- 어느 요청이 실패했는지는 남기지 않음. 실패 문구에 대상의 응답이 들어감

## 아직 켤 수 없는 까닭

`cmd/worker/handlers.go`에 등록하지 않음. `bots/deploy-verify`를 켜면 워커가 시작하지 않고 CI의 `TestHandlers_CoverDefinitions`도 실패함

| 필요한 것 | 지금 |
|---|---|
| 확인용 네임스페이스에서 Job을 만들고 지우고 Pod 로그를 읽는 권한 | 워커에 없음. 워커가 새 권한을 갖는 일이라 README 「권한 경계」 표를 바꾸는 사람의 리뷰가 필요함 |
| 설정 저장소를 읽는 GitHub 토큰 | 워커에 없음 |
| 규칙 파일, 확인 이미지, 네임스페이스 이름 | 워커 설정에 없음 |

## 승격 제안을 내지 않는 까닭

deploy-check의 `promote.New`가 `promote_deploy` 제안을 만들지만 이 실행에는 필요한 값이 없음

| 필요한 것 | 지금 |
|---|---|
| 배포 노트 | `deployverify.Handler`가 만들지 않음. `deploycheck notes`가 따로 만듦 |
| `CheckRun` 객체의 id | 확인 결과를 온톨로지 객체로 올리는 경로가 없음 |
| 확인한 설정 커밋(`bound_sha`) | `handler.ProposedAction`에 자리가 없음 |
| 정의의 `actions` | 비어 있음. 온톨로지의 액션 정의는 제안하는 봇을 `deploy-check`로 적어 이 봇의 id와도 다름 |

## 확인한 것과 못 한 것

- 확인: push 세 건이 통과, 실패, 시간 초과로 기록에 남음. 실제 Postgres와 Temporal, 가짜 Job 실행기와 설정 저장소. `TestDeployVerify_PushToRecord`
- 확인: 서비스 여럿, 무시한 이벤트, 취소 뒤 다시 시도, 설정 저장소를 읽지 못함. `go test ./handler/deployverify`
- 못 함: 관문의 웹훅부터 잇는 것, 실제 Kubernetes Job, 실제 GitHub의 파일 읽기
- 못 함: 실패한 서비스의 관련 PR 계산(`Suspects`). GitHub 토큰과 이전 통과 기록이 필요함
- 못 함: 본문이 커서 `body_ref`로 넘어온 push의 배포 확인. 처리기 활동은 객체 저장소에서 본문을 읽음

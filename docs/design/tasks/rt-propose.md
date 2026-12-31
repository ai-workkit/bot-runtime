# 제안 제출 계약

- 이슈: #29
- 근거: [처리기 계약](rt-handler.md), [워크로드 토큰](rt-wltoken.md), ontology `docs/design/proposals.md`와 `api/openapi.yaml`의 `POST /v1/proposals`, ADR-0002

## 목표

- 처리기가 낸 `ProposedAction`을 정의의 `actions`와 대조한 뒤 온톨로지 제안 API에 냄
- 제안하는 봇과 대신하는 사람은 토큰에서만 정해지고, 워커가 바꿀 수 없음
- 다시 시도해도 제안은 하나

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 승인·거절·만료·실행 결과를 워크플로가 받는 일 | #29의 남은 부분. 보내는 쪽의 계약이 없음 |
| 에이전트와 선언형 봇의 제안 | 없음. 두 종류는 아직 제안을 내지 않음 |
| 검증 규칙과 제안 수의 상한 | ontology |

## 결정

### 토큰 발급과 제출을 디스패처의 활동 하나로 묶음

| 안 | 판단 |
|---|---|
| 디스패처가 발급하고 워커가 제출 | 쓰지 않음. `propose` 토큰이 모델 출력을 읽는 프로세스와 Temporal 실행 기록에 남음 |
| 게시기가 발급하고 제출 | 쓰지 않음. 게시 토큰과 서명 키가 한 프로세스에 모임 |
| 디스패처가 발급하고 제출(채택) | 토큰이 디스패처의 메모리와 온톨로지로 가는 요청에만 있음. 디스패처는 모델을 부르지 않고 게시 토큰이 없음 |

- 활동 이름은 `propose.submit`, 큐는 디스패처만 받는 `dispatcher`
- 활동의 인자는 제안의 내용(`action`, `params`, `reason`, `evidence_refs`, `attachments`)뿐. 봇, 버전, 요청자, `traceparent`는 Temporal 실행 기록에서 읽은 작업으로 정함. 읽는 자리는 [서명 키는 디스패처에만](rt-wltoken.md#서명-키는-디스패처에만)의 표
- 토큰은 시도마다 새로 만들고 `query` 범위는 넣지 않음

### 토큰의 시작 시각은 활동을 부른 때

- 실행은 동시 실행 자리를 1시간까지 기다릴 수 있음. 워크플로가 시작한 때부터 세면 자리를 기다린 실행은 제안을 내지 못함
- 부른 때는 Temporal 서버가 적은 값이고 다시 시도해도 같음. 서버의 시계가 앞서면 지금 시각을 씀
- 만료는 `min(부른 때 + 정의의 timeout, deadline)`

### 멱등

- 온톨로지가 제안 ID를 봇, trace ID, 내용의 해시로 정함. 같은 실행이 같은 내용을 다시 보내면 제안 하나
- 활동은 응답이 없거나 503이면 같은 요청을 다시 보냄. 이미 거부한 제안은 처음의 거부를 돌려받음

### 카드는 디스패처가 채움

- 접수 응답에는 게시기에 넘길 정의 버전과 대상이 없음. 디스패처가 자기가 보낸 내용으로 카드를 다시 만들어 `card_sha256`과 같은 정의에서 두 값을 채움. 한 액션의 버전이 둘이어도 하나로 정해짐
- 같은 정의가 없으면 접수된 카드가 보낸 제안과 다른 것이라 `proposal_answer`로 실패함

## 결과

`Receipt`의 `status`

| 값 | 뜻 | 함께 있는 값 |
|---|---|---|
| `pending` | 접수됨 | `proposal_id`, `expires_at`, `card` |
| `approved`, `rejected`, `expired`, `executed`, `failed` | 다시 보낸 사이에 결정됨 | `proposal_id` |
| `refused` | 거부 | `refusal`. 온톨로지가 거부했으면 `proposal_id` |

- `refusal`은 온톨로지의 코드(`validation:<id>`, `limit:<이름>`, `gate:<코드>`)이거나 보내기 전에 거부한 이유
  - `action_not_declared`: 정의의 `actions`에 없는 액션
  - `approval_revoked`: [무승인 권한을 회수한](rt-killswitch.md#무승인-동작-권한-회수) 봇의 정책 승인 액션

활동의 오류

| 종류 | 이유 | 다시 시도 |
|---|---|---|
| `proposal_unavailable` | 응답 없음, 5xx, 429, 408 | 예 |
| `proposal_version` | 디스패처의 정의에 없는 봇이나 버전. 배포 중일 수 있음 | 예 |
| `proposal_timeout` | 실행의 시간이 끝남 | 아니요 |
| `proposal_request` | 그 밖의 4xx와 리다이렉트 | 아니요 |
| `proposal_answer` | 응답을 읽을 수 없거나 카드가 보낸 제안과 다름 | 아니요 |
| `proposal_run` | 디스패처나 Schedule이 시작한 실행이 아님, 작업을 읽을 수 없음 | 아니요 |
| `proposal_unconfigured` | 디스패처에 온톨로지 설정이 없음 | 아니요 |

- 오류에는 HTTP 상태와 응답의 `code`만 적음. 온톨로지의 `reason`에는 파라미터의 값이 들어 있을 수 있어 옮기지 않음
- 취소돼도 도는 활동의 결과를 기다림. 접수된 제안의 ID가 실행 기록에서 빠지지 않음
- 다시 시도하는 상한은 토큰의 만료에 시도 하나(30초)를 더한 시간

## 디스패처 설정

| 환경 변수 | 값 |
|---|---|
| `DISPATCHER_ONTOLOGY_URL` | 온톨로지 주소. `https`만 받고 루프백 주소만 `http` 허용 |
| `DISPATCHER_WLTOKEN_KEY_FILE` | [서명 키](rt-wltoken.md#키) 파일 |
| `DISPATCHER_ONTOLOGY_CA_FILE` | 온톨로지 인증서를 확인할 CA(PEM). 비면 시스템 인증서 |

- 모두 비면 디스패처는 뜨고, 제안을 낸 실행만 `proposal_unconfigured`로 실패함
- 하나라도 있으면 주소와 키가 모두 맞아야 시작함

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 정의에 없는 액션, 회수한 봇의 정책 승인 액션 거부 | `TestSubmit_RefusesBeforeSending` |
| 봇, 요청자, trace를 실행 기록에서 읽음. 부모 실행, 다른 실행의 작업, 봇의 큐에서 만든 예약 작업 거부 | `TestTaskOf`, `TestSubmit_RealHistory`(통합) |
| 토큰의 claim과 만료, 정의 버전 | `TestSubmit_Pending`, `TestSubmit_Definition` |
| 거부와 만료를 성공으로 읽지 않음, 4xx를 다시 보내지 않음, 리다이렉트를 따라가지 않음 | `TestSubmit_Answers` |
| 카드가 보낸 제안의 것 | `TestSubmit_PicksVersion`, `TestSubmit_Answers` |
| 다시 보내도 같은 요청 | `TestSubmit_RetrySendsSame`, `TestSubmit_RealHistory`(통합) |
| 오류와 실행 기록에 토큰과 값이 없음 | `TestSubmit_ErrorsHideValues`, `TestSubmit_RealHistory`(통합) |
| 취소돼도 접수된 제안의 ID를 받음 | `TestSubmit_RealHistory`(통합) |
| 주소와 키를 함께 확인 | `TestOntology`(`cmd/dispatcher`) |

## 남은 것

- 승인·거절·만료·실행 결과를 실행이 알 수 없음. 필요한 것은 둘 중 하나
  - 런타임이 제안의 상태를 읽을 수 있는 온톨로지 API. 지금 `GET /v1/proposals/{id}`는 승인 게이트의 서명만 받고, 끝난 제안은 모두 404이고, 응답에 상태가 없음
  - bot-approval이 워크플로에 결과와 승인 문서를 보내는 계약. 지금 승인 문서는 게이트의 파일로만 나감
  - 같은 제안을 다시 보내 상태를 읽는 방법은 쓰지 않음. 토큰이 실행의 `timeout`과 함께 끝나 하루까지인 승인 기한을 덮지 못하고, 409가 승인과 거절을 구분하지 않음
- 워커가 장악되면 그 워커가 받은 실행의 봇으로 정의의 `actions` 안에서 제안을 낼 수 있음. 실행을 새로 꾸며 시작하는 것은 bot-deploy#34의 Authorizer가 막아야 함
- 제안에 `body_origins`를 넣을 자리가 온톨로지 API에 없음. 외부 글을 읽은 실행인지는 승인 카드에 보이지 않음

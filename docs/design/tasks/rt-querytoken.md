# 질의 토큰 발급 계약

- 이슈: #227
- 근거: [워크로드 토큰](rt-wltoken.md), [제안 제출](rt-propose.md), [선언형 실행](rt-decl.md#온톨로지-저장된-질의), ADR-0002

## 목표

- 온톨로지 저장된 질의를 부를 `query` 토큰을 실행마다 발급해 그 실행의 프록시에 넘김
- 봇, 요청자, 질의 목록, 만료는 디스패처가 정하고 워커가 바꿀 수 없음
- 토큰의 평문은 디스패처와 부탁한 워커의 메모리, 프록시의 `token_file`에만 있음
- 기본은 꺼짐

## 범위 밖

| 항목 | 맡는 곳 |
|---|---|
| 에이전트 실행의 질의 토큰. 프록시를 둘 곳이 정해지지 않음 | [에이전트 계약의 남은 연결](rt-agent.md#남은-연결) |
| Temporal 역할, 네트워크, 워커 이미지의 bot-guard, 차트 값 | 아래 「켜기 전에 필요한 것」 |
| 질의를 쓰는 봇 정의를 켜는 일 | 봇마다 따로 |

## 결정

### 디스패처가 발급하고, 이력에는 감싼 토큰만 남김

| 안 | 이력에 남는 것 | 토큰을 볼 수 있는 쪽 | 더 필요한 것 | 판단 |
|---|---|---|---|---|
| 활동 결과로 돌려주고 Payload Codec이 없으면 시작하지 않음 | 코덱으로 암호화한 토큰 | 코덱 서버로 이력을 보는 사람과 코덱 키가 있는 모든 프로세스가 만료 전까지 | 없음 | 쓰지 않음. 이력을 볼 권한이 그 봇으로 질의할 권한이 됨 |
| 워커에 오래 쓰는 키를 두고 그 공개 키로 감쌈 | 감싼 토큰 | 그 키를 가진 모든 워커 | 워커의 새 비밀값과 키 교체 | 쓰지 않음. 키 하나가 새면 만료 전의 토큰이 모두 풀림 |
| 부탁할 때마다 만든 일회용 공개 키로 감쌈(채택) | 공개 키와 감싼 토큰 | 부탁한 워커 프로세스 | 워커가 자기 워크플로에 Update를 보낼 Temporal 권한 | 비밀 키가 메모리에만 있어 이력, 코덱 키, 다른 워커로는 풀 수 없음 |
| 디스패처가 토큰을 내주는 HTTP 서버 | 없음 | 부탁한 워커 | 새 수신 포트와 호출자 확인 | 쓰지 않음. 서명 키가 있는 프로세스에 수신 주소가 생김 |

- Temporal은 비밀값을 활동의 인자와 결과로 주고받지 말라고 안내함([글](https://temporal.io/blog/how-to-protect-sensitive-data-in-a-temporal-application), [데이터 암호화](https://docs.temporal.io/production-deployment/data-encryption)). 감싼 값만 남기면 코덱이 켜졌는지에 기대지 않음
- 감싸기는 표준 라이브러리 `crypto/hpke`(RFC 9180)의 DHKEM(X25519), HKDF-SHA256, AES-256-GCM. 토큰이 하루 안에 만료되므로 양자내성 KEM은 쓰지 않음
- HPKE의 `info`는 워크플로 ID, 실행 ID, 봇 id. 다른 실행의 감싼 토큰을 옮겨 넣으면 풀리지 않음
- HPKE 기본 모드는 보낸 쪽을 증명하지 않음. 이력을 쓸 수 있는 쪽이 가짜 토큰을 감싸 보내면 온톨로지가 서명을 보고 거부함

### 사슬은 그대로 둠

- [Transaction Tokens For Agents 초안](https://datatracker.ietf.org/doc/draft-araut-oauth-transaction-tokens-for-agents/)은 `sub`에 요청자, [RFC 8693](https://www.rfc-editor.org/rfc/rfc8693#section-4.1)의 `act`에 에이전트를 담음. 개인 초안이고 판마다 필드가 바뀌었음
- `wltoken.v1`의 `on_behalf_of`, `sub`, `act_chain`에 같은 정보가 있어 형식을 바꾸지 않음. 요청자와 사슬을 발급하는 쪽이 정하고 워커가 바꾸지 못한다는 점은 초안과 같음

### 흐름

1. 봇의 활동이 X25519 키 쌍을 만들고 자기 워크플로에 Update `query_token`을 보냄. 인자는 공개 키 하나
2. 워크플로는 봇의 활동이 도는 동안만 받음. 공개 키를 디스패처 전용 큐 `dispatcher`의 활동 `query_token.mint`에 넘김
3. 디스패처가 실행 기록에서 작업과 시작 시각을 읽어 토큰을 만들고 공개 키로 감싸 돌려줌
4. 활동이 비밀 키로 풀어 프록시의 `token_file`에 씀

- 같은 실행이라도 부탁할 때마다 토큰(`jti`)과 키가 다름
- 봇의 활동이 끝난 뒤의 Update와 공개 키가 아닌 인자는 워크플로가 이력에 남기지 않고 거부함
- Update를 부탁하지 않는 실행의 이력은 전과 같음

### 디스패처가 확인하는 것

| 확인 | 어긋나면 |
|---|---|
| 작업은 [디스패처가 쓴 자리](rt-wltoken.md#서명-키는-디스패처에만)에서만 읽음. 부모 워크플로가 있는 실행은 거부 | `query_token_run` |
| 작업의 `task_id`가 워크플로 ID와 같고, 예약이면 워크플로 ID가 그 봇의 것 | `query_token_run` |
| 켜진 정의의 버전이 작업의 `bot_version`과 같음 | `query_token_version`. 배포 중일 수 있어 1분까지 다시 시도 |
| `kind`가 `declarative`나 `handler` | `query_token_run` |
| 정의의 `tools`에 온톨로지 질의가 있음. 토큰에는 그 질의만 담김 | `query_token_run` |
| 이 실행이 봇의 큐로 활동을 보냄 | `query_token_run` |
| 만료 전 | `query_token_timeout` |
| 발급을 켬 | `query_token_unconfigured` |

`query_token_version` 말고는 다시 시도하지 않음. 봇의 활동도 이 구분을 따름

### 만료는 봇의 활동을 처음 부른 때부터

- `min(봇의 큐로 처음 활동을 보낸 때 + 정의의 timeout, deadline)`. 서버가 적은 시각이고, 활동이 다시 시도되거나 토큰을 다시 부탁해도 같음
- 워크플로가 시작한 때부터 세지 않음. 동시 실행 자리를 1시간까지 기다릴 수 있어 기다린 실행은 질의하지 못함([제안과 같은 이유](rt-propose.md#토큰의-시작-시각은-활동을-부른-때))
- 에이전트에 일을 맡긴 뒤 다시 불린 처리기도 첫 호출부터 셈. 에이전트가 오래 돌았으면 토큰을 받지 못함. 한 실행의 토큰이 늦게 끝나는 길을 만들지 않으려는 것이고, work-bot의 코드 질문은 질의를 쓰지 않아 걸리지 않음

### 토큰 파일

- 정상 종료, 실패, 취소, 패닉이면 그 실행이 프록시를 끝내고 디렉터리를 지움
- 워커가 `SIGKILL`로 죽으면 파일이 남음. 다음에 뜬 워커가 작업을 받기 전에 `WORKER_QUERY_DIR`에 남은 실행 디렉터리를 모두 지움. 워커가 다시 뜨지 않으면 만료될 때까지 남으므로 디렉터리를 컨테이너와 함께 없어지는 tmpfs에 둠
- 디렉터리는 워커 하나만 씀. 잠금 파일을 잡지 못하면 시작하지 않음. 살아 있는 워커의 토큰을 지우지 않으려는 것

## 설정

| 환경 변수 | 프로세스 | 값 |
|---|---|---|
| `DISPATCHER_QUERY_TOKENS` | 디스패처 | `on`이면 발급함. [제안과 같은 서명 키](rt-propose.md#디스패처-설정)가 있어야 시작함 |
| `WORKER_QUERY_GUARD` | 선언형 정의가 있는 활동 워커 | bot-guard 실행 파일의 절대 경로 |
| `WORKER_QUERY_CONFIG` | 같음 | 질의 프록시의 설정. 형식은 [`examples/proxy/ontology-queries.toml`](../../../examples/proxy/ontology-queries.toml) |
| `WORKER_QUERY_DIR` | 같음 | 토큰 파일과 소켓을 둘 디렉터리의 절대 경로. 유닉스 소켓의 경로 길이 때문에 짧아야 함 |

- 워커의 셋은 모두 있거나 모두 비어야 함. 비면 질의를 쓰는 정의로 시작하지 않음(전과 같음)
- 워크플로 워커에 이 값이 있으면 시작하지 않음
- 처리기는 `workbot.StoredQueries((*declarative.Queries).Open)`으로 선언형과 같은 길을 씀. `handler/workbot`은 [다른 까닭](rt-workbot.md#아직-켤-수-없는-까닭)으로 아직 등록하지 않음

## 켜기 전에 필요한 것

- Temporal의 `worker` 역할에 `UpdateWorkflowExecution`, `PollWorkflowExecutionUpdate`(bot-deploy). 없으면 토큰을 부탁한 실행이 권한 오류로 실패함
- 워커에서 온톨로지 API로 나가는 네트워크, 워커 이미지의 bot-guard, `WORKER_QUERY_DIR`로 쓸 tmpfs

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 봇, 요청자, 질의를 실행 기록과 디스패처의 정의에서 정함. 부모 실행, 다른 봇, 모르는 버전 거부 | `TestMint_ReadsRun` |
| 만료가 늦어지지 않음 | `TestMint_ExpiryDoesNotMove`, `TestExecute_QueryTokenFromDispatcher`(통합) |
| 꺼짐, 다른 kind, 공개 키가 아닌 인자 거부 | `TestMint_Refuses`, `TestMinter`(`cmd/dispatcher`) |
| 자기 실행의 것으로 감싼 토큰만 풂. 부탁할 때마다 새 키 | `TestAsk_OpensOnlyOwn` |
| 봇의 활동이 도는 동안만 받음 | `TestServe`, `TestRun_ServesQueryToken`(`workflow`) |
| 코덱이 없어도 이력에 토큰과 경로가 없음 | `TestExecute_QueryTokenFromDispatcher`(통합) |
| 취소와 죽음 뒤에 토큰 파일이 없음 | `TestExecute_CancelRemovesToken`(통합), `TestOwn_ClearsAfterDeadWorker` |
| 결과, 오류, 로그, 프록시의 인자와 환경 변수에 토큰이 없음 | `TestRun_StoredQueries` |
| 에이전트 CLI의 환경 변수, 인자, 표준 입력에 토큰과 경로가 없음 | `TestAgent_EnvironmentHasNoToken` |

## 남은 것

- 워커의 Temporal 인증서는 봇마다 나뉘지 않음. 장악된 워커는 `worker` 역할로 다른 봇의 도는 실행에도 토큰을 부탁할 수 있음. 그 봇의 정의에 적힌 질의와 그 실행의 요청자 권한까지이고, 실행의 시간 상한에 끝남
- 토큰 하나를 만료 전에 폐기하는 방법은 없음
- 실제 온톨로지 API와 사내 Temporal 역할로 실행해 보지 못함

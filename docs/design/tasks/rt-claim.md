# 큰 값의 객체 저장소 보관과 참조

- 작업: `rt.claim.impl`(#20)
- 앞 계약: [Payload Codec](rt-codec.md), [작업의 `body_ref`](rt-task.md#본문은-128kib까지-작업에-넣음), [ADR-0006](https://github.com/ai-workkit/bot-deploy/blob/main/docs/decisions/0006-사내-로컬-동일-배포.md)(객체 저장소는 S3 API로만 부름)
- 코드: `claim/claim.go`, `claim/body.go`, `claim/retention.go`, `cmd/dispatcher/claim.go`, `migrations/0008_claim.sql`, `migrations/0016_claim_grants.sql`

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| 활동의 결과에 `Put`과 `Get`을 부르기 | 활동을 만드는 이슈(#25, #27, #29). 지금 부르는 활동이 없음 |
| 전용 작업 큐 워커(TypeScript)의 본문 읽기 | 정해지지 않음. 그런 정의의 큰 이벤트는 거절 |
| 버킷, S3 계정, NetworkPolicy | bot-deploy |

## 값과 참조

| 값의 크기 | `Value`의 JSON |
|---|---|
| 128KiB(`MaxInline`)까지 | `{"inline": "<base64>"}` |
| 128KiB 초과 | `{"ref": {"uri": "s3://<버킷>/claim/<난수>", "sha256": "<16진 64자>", "size": <바이트>}}` |

- `sha256`과 `size`는 암호화하기 전 값의 것. `task.v1`의 `body_ref`와 같은 뜻
- 객체 이름은 난수. 값의 해시를 이름에 쓰면 버킷 목록만 볼 수 있는 사람이 짐작한 값과 맞춰 볼 수 있음
- 활동이 다시 시도되면 객체를 새로 씀. 앞 시도의 객체도 같은 정리를 거침
- `Get`은 `inline`과 `ref`가 둘 다 있거나 둘 다 없으면 거부. 비어 있는 `Value`가 빈 값으로 처리되지 않음

## 이벤트 본문

| 순서 | 하는 곳 | 하는 일 |
|---|---|---|
| 1 | 디스패처 | 차단을 확인한 뒤, 워크플로를 시작하기 직전에 128KiB를 넘는 본문을 `PutBody`로 쓰고 작업의 `body`를 `body_ref`로 바꿈 |
| 2 | 처리기, 선언형, 에이전트 활동 | `Reader`로 읽어 `body`에 채움. 아래 「읽을 때 확인하는 것」을 모두 확인. 처리기와 프롬프트는 본문이 어디서 왔는지 모름 |
| 3 | 디스패처 | 시작할 때와 그 뒤 6시간마다 `Clean`을 부름. 한 번은 5분까지. 실패하면 `경보 claim` 로그를 남기고 다음 주기에 다시 함 |

- 쓰지 못하면 시작하지 않고 커서를 둔 채 [다시 시도](rt-wfid.md#dispatcher-run)함. 저장소가 멈추면 큰 이벤트 뒤의 이벤트도 기다림. 건너뛰면 그 이벤트를 잃음
- 쓴 뒤 시작만 실패하면 같은 페이지에서는 쓴 객체를 다시 씀. 프로세스가 죽어 새로 쓴 객체와 시작하지 못한 실행의 객체는 `Clean`이 지움
- 게시기는 inbox의 이벤트로 게시 대상을 다시 정하고 본문은 쓰지 않음. 저장소 설정이 없어도 큰 이벤트의 답을 올림
- 같은 이벤트를 받는 봇마다 객체를 따로 씀. 객체는 워크플로 하나를 따라 지워짐
- `kind: external` 정의는 저장소 설정이 있어도 `ErrBodyTooLarge`로 거절. 전용 워커가 `body_ref`를 읽지 못함
- 활동은 읽기에 20초까지 씀. 연결 실패, 없는 객체, 모르는 키는 `claim_read`로 30초 뒤 다시 시도하고, 값이 다르거나 버킷이 다르면 다시 시도하지 않음
- 선언형 봇은 본문을 2바이트당 한 토큰으로 어림하므로 128KiB 본문이 65,536토큰. `max_tokens_per_run`이 이보다 작으면 본문을 읽고도 `declarative_budget`으로 끝남

## 활동 안에서만 읽고 씀

- `Put`과 `Get`은 활동의 `ctx`가 아니면 `ErrOutsideActivity`. 128KiB 이하인 값도 같음. `PutBody`는 워크플로 밖의 디스패처만 부르는 예외
- 워크플로는 `Value`를 활동의 결과로 받아 다음 활동의 인자로 넘기기만 함

```go
// 활동
func (w *Worker) Search(ctx context.Context, query string) (claim.Value, error) {
	out, err := w.tool.Call(ctx, query)
	if err != nil {
		return claim.Value{}, err
	}
	return w.claims.Put(ctx, out)
}

// 워크플로
var found claim.Value
err := workflow.ExecuteActivity(ctx, "search", query).Get(ctx, &found)
err = workflow.ExecuteActivity(ctx, "answer", found).Get(ctx, &out)
```

- 참조를 다른 워크플로에 넘기지 않음. 객체는 `Put`을 부른 워크플로를 따라 지워짐. 넘겨야 하면 받는 쪽의 활동이 `Get` 뒤 `Put`으로 새 객체를 만듦
- Continue-As-New로 이어진 실행은 워크플로 ID가 같아 참조를 그대로 넘겨도 됨

## 객체의 형식

- 값을 `binary/plain` 페이로드에 담아 `codec.Encode`로 암호화한 `Payload`의 protobuf 바이트. 키 파일과 형식이 Temporal 페이로드와 같음
- 키 교체의 3단계로 넘어가기 전에 옛 키로 쓴 객체가 없는지 확인. `<S>`는 2단계로 모두 다시 시작한 시각이고 결과가 0이어야 함

```sql
SELECT count(*) FROM claim_object WHERE written_at < '<S>';
```

## 읽을 때 확인하는 것

| 순서 | 확인 | 다르면 |
|---|---|---|
| 1 | `uri`가 `s3://<설정한 버킷>/claim/<난수 26자>`와 글자까지 같은 형식 | `claim_uri`. 저장소에 요청을 보내지 않음 |
| 2 | 코덱의 인증 태그 | `claim_mismatch` |
| 3 | 크기와 SHA-256 | `claim_mismatch` |

- 두 종류 모두 다시 시도하지 않는 `ApplicationError`. 다시 읽어도 같은 결과임
- 코덱의 인증 태그는 같은 키로 쓴 다른 객체로 바꿔치기한 경우를 막지 못함. SHA-256이 막음
- 키 파일에 없는 키면 `*codec.UnknownKeyError`를 감싼 오류. 키를 바로잡으면 읽을 수 있어 활동의 재시도 정책을 따름
- 저장소 연결 실패와 없는 객체도 재시도 정책을 따름
- 참조의 크기보다 1KiB 넘게 큰 객체는 그 크기까지만 읽고 거부
- 오류 문구에 값, 해시, `uri`를 적지 않음

## 보관 기간

객체는 워크플로의 히스토리가 지워진 뒤 7일을 더 둠. 버킷의 수명 주기 규칙은 쓴 때부터 세므로 승인을 오래 기다리는 실행의 객체를 먼저 지울 수 있어 쓰지 않음

`Put`은 객체를 쓰기 전에 `claim_object`에 행을 넣음. `Clean`은 `check_at`이 지난 행마다 Temporal에서 그 워크플로 ID의 가장 최근 실행을 찾음

| 실행 | 하는 일 | 다음 `check_at` |
|---|---|---|
| 실행 중 | 그대로 둠 | 지금 + 네임스페이스 보관 기간 |
| 끝남 | 그대로 둠 | 끝난 시각 + 보관 기간. 이미 지났으면 한 시간 뒤 |
| 없음(처음) | `history_gone`을 참으로 적음 | 7일 뒤 |
| 없음(`history_gone`이 참) | 객체를 지운 뒤 행을 지움 | |

- 보관 기간은 `Clean`이 네임스페이스에서 읽음. bot-deploy가 값을 바꿔도 코드를 고치지 않음
- 다시 확인할 때 실행이 보이면 `history_gone`을 거짓으로 되돌리고 처음부터 셈
- 객체를 쓰기 전에 행을 넣고 객체를 지운 뒤에 행 삭제를 커밋하므로 어디서 죽어도 행 없는 객체가 남지 않음
- `namespace`가 다른 행은 보지 않음. 다른 네임스페이스에서 찾으면 모든 실행이 없는 것으로 나와 객체를 잃음
- 행을 잠그고 처리해 여러 프로세스가 함께 불러도 됨. 오류가 나면 멈추고 다음에 부를 때 이어서 함
- 7일과 한 시간은 설계 값이고 측정값이 아님
- 버킷의 버전 관리는 끔. 켜면 지운 객체의 이전 버전이 남음

## 설정

| 환경 변수 | 디스패처, 활동 워커(`record` 큐 제외) |
|---|---|
| `CLAIM_S3_ENDPOINT` | 저장소 주소 |
| `CLAIM_S3_BUCKET` | 버킷 이름 |
| `CLAIM_S3_ACCESS_KEY_FILE`, `CLAIM_S3_SECRET_KEY_FILE` | 계정의 키가 든 파일. 디스패처와 워커가 다른 계정을 씀 |
| `CLAIM_S3_REGION` | 비면 `us-east-1` |

- 모두 비면 큰 이벤트를 지금처럼 [거절](rt-route.md#작업이-되지-않은-이벤트)함. 일부만 있으면 시작하지 않음
- 켜는 순서는 활동 워커 먼저, 디스패처 다음. 반대면 그 사이의 큰 이벤트가 워커에서 실패로 끝남. 끌 때는 디스패처 먼저
- 차트의 값은 `claimS3`. 켜기 전에 배포할 것과 켜고 끄는 절차는 [차트 문서](rt-image.md#큰-이벤트-본문의-저장소)
- 끄면 `Clean`도 멈춤. 남은 객체는 다시 켠 뒤에 지움
- 디스패처의 `claim.Open`은 마이그레이션이 없거나 버킷에 닿지 못하면 오류라 프로세스가 시작하지 않음
- 워커의 `claim.NewReader`는 연결을 확인하지 않음. 확인에 필요한 목록 권한을 워커에 주지 않으려는 것이고, 틀린 설정은 첫 큰 이벤트에서 `claim_read`로 드러남
- 워크플로 워커는 `CLAIM_S3_ACCESS_KEY_FILE`이나 `CLAIM_S3_SECRET_KEY_FILE`이 있으면 시작하지 않음

- S3 클라이언트는 [`netout`](rt-egress.md)을 거치지 않음. 사내 저장소만 부르고 로컬 주소는 `http`임. `HTTPS_PROXY`를 쓰는 프로세스는 저장소 호스트를 `NO_PROXY`에 넣음
- SDK가 기본으로 붙이는 CRC32 체크섬은 끔. 값은 `Get`이 SHA-256으로 확인함

| 프로세스 | DB 역할의 `claim_object` | 버킷 |
|---|---|---|
| 디스패처 | `bot_dispatcher`: `SELECT`, `INSERT (key, namespace, workflow_id)`, `UPDATE (history_gone, check_at)`, `DELETE` | 목록, `claim/`의 쓰기와 지우기 |
| 활동 워커(`core`, `domain-*`, `agent`) | 없음 | `claim/`의 읽기 |

- 활동의 결과에 `Put`을 쓰는 워커가 생기면 그때 `INSERT`와 쓰기 계정을 따로 정함
- `Open`은 버킷에 `HeadBucket`을 보냄. SeaweedFS에서는 버킷의 `List` 권한이 필요함

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| SHA-256과 크기 불일치 거부 | `TestGet_RejectsMismatch` |
| 허용한 버킷 밖 `uri` 거부 | `TestGet_RejectsForeignURI` |
| 활동 밖에서 부르기 거부 | `TestOutsideActivity` |
| 모르는 키의 재시도 | `TestGet_UnknownKeyIsRetryable` |
| 참조보다 큰 객체를 다 읽지 않음 | `TestGet_StopsAtRefSize` |
| 빈 `Value` 거부 | `TestGet_RejectsAmbiguousValue` |
| 오류에 값을 적지 않음 | `TestErrorsHideValue` |
| 1MB 도구 출력을 다룬 히스토리가 16KiB 이하, 객체는 암호문 | `TestHistoryHoldsOnlyRef`(통합) |
| 객체보다 행을 먼저 씀 | `TestPut_RecordsBeforeWriting`(통합) |
| 보관 기간 + 7일, 객체를 지우지 못하면 행을 남김 | `TestClean_KeepsObjectUntilWeekAfterHistory`(통합) |
| 다시 보이는 실행의 객체 보존 | `TestClean_HistoryBack`(통합) |
| 히스토리 삭제가 밀렸을 때의 확인 간격 | `TestClean_HistoryDeletionIsLate`(통합) |
| 다른 네임스페이스의 객체 보존 | `TestClean_OtherNamespace`(통합) |
| 설정 오류면 시작하지 않음 | `TestOpen_Rejects`(통합), `TestReadBucket` |
| 큰 본문은 참조만 작업에 남음 | `TestDispatcher_ClaimsLargeBody`, `TestRunCommand_ClaimsLargeBody`(통합. 히스토리 32KiB 이하) |
| 본문을 쓰지 못하면 시작하지 않음 | `TestDispatcher_ClaimRetries` |
| 차단된 봇의 본문은 쓰지 않음 | `TestDispatcher_BlockedBotClaimsNothing` |
| 큰 이벤트의 답을 게시기가 올림 | `TestPublishOutput_LargeEvent` |
| 전용 워커의 큰 이벤트 거절 | `TestRoute_ExternalRejectsLargeBody` |
| 활동마다 본문을 채움, 읽지 못하면 모델과 처리기를 부르지 않음 | `TestRun_LoadsBodyRef`(`handler`, `worker/declarative`, `worker/agent`) |
| 읽기 오류의 재시도 구분 | `TestReader_FinalErrors`, `TestReader_RetriesLater` |
| 디스패처의 DB 권한만으로 쓰고 지움 | `TestPutBody_DispatcherRole`(통합) |
| 다른 역할의 `claim_object` 거부 | `TestRoles_Denied`(통합) |
| 정리의 주기와 시간 상한 | `TestCleanClaims` |

## 남은 것

- Web UI에서 참조가 가리키는 값을 보는 `/download`
- 정리한 수와 밀린 행 수의 지표

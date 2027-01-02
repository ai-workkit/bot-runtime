# 출력 검사와 Slack·GitHub 게시

- 작업: `rt.publish.impl`(#28), 방의 공개 범위 확인(#34, #178), 리뷰 id의 기록(#78), 방의 끼어들기 상한(#35)
- 앞 계약: [작업 메시지 task.v1과 output.v1](rt-task.md), [트리거 라우팅](rt-route.md), [무승인 동작 권한 회수](rt-killswitch.md#무승인-동작-권한-회수), [외부로 나가는 HTTP](rt-egress.md), [페이로드 암호화](rt-codec.md), [승인 문서 v2](https://github.com/ai-workkit/bot-approval)
- 코드: `publish/`, `cmd/publisher/main.go`, `migrations/0009_publication.sql`, `migrations/0015_publication_refused.sql`, `migrations/0012_notice_grants.sql`, `migrations/0017_interject_limit.sql`
- 승인 카드의 화면과 버튼 값: bot-approval의 [게이트 API](https://github.com/ai-workkit/bot-approval/blob/main/docs/gate-api.md)와 `card` 패키지

## 범위 밖

| 항목 | 맡는 이슈 |
|---|---|
| `publish.output`을 부르는 워크플로 | [task.v1 워크플로](rt-task-workflow.md) |
| 승인된 뒤 `publish.approved`를 부르는 워크플로 | [task.v1 워크플로](rt-task-workflow.md#승인된-리뷰) |
| 기록을 내보내는 일 | [실행 기록](rt-record.md)(#30). 게시기는 리뷰의 id를 넘김 |
| `dismiss_review_comment`(되돌리기) | 아래 「남은 것」 |
| 배포 차트 | bot-deploy |
| `publication` 표의 `GRANT` | 이 저장소의 마이그레이션([DB 역할과 권한](../db-roles.md)) |

## 활동

`cmd/publisher`가 `publisher` 큐에서 받음. 모델을 부르지 않고, 워커는 게시 토큰을 갖지 않음

| 활동 | 받는 값 | 승인 문서 | 올리는 곳 |
|---|---|---|---|
| `publish.output` | `task.Task`, `task.Output` | 필요 없음 | 작업을 부른 Slack 방·스레드(근거에 따라 [요청자의 개인 메시지](#방의-공개-범위)), GitHub 이슈·PR의 댓글 |
| `publish.approved` | `publish.Approved` | v2 봉투가 있어야 함. 워크플로는 제안 ID만 넘김([아래](#승인-문서를-받는-길)) | PR 리뷰 하나(`post_review_comment`) |
| `publish.card` | `publish.ApprovalCard` | 필요 없음 | 설정한 승인 방의 승인 카드 하나([아래](#승인-카드)) |
| `publish.decision` | `publish.Waiting` | 필요 없음 | 없음. 온톨로지에서 [제안의 상태](rt-task-workflow.md#결정을-기다림)를 읽음 |

```go
ctx = workflow.WithActivityOptions(ctx, publish.Options())
err := workflow.ExecuteActivity(ctx, publish.OutputActivity, t, output).Get(ctx, &receipt)     // publish.Receipt
err = workflow.ExecuteActivity(ctx, publish.ApprovedActivity, approved).Get(ctx, &receipt)
```

- `Receipt.Run`은 실행 기록에 더할 값. 아래 「리뷰 id의 기록」
- `Receipt.Ref`는 Slack이면 `<방>/<ts>`, GitHub이면 댓글이나 리뷰의 id. 본문이나 게시 대상이 없어 올리지 않았으면 빈 값

## 게시 대상

- 활동이 받은 작업의 `reply_to`를 쓰지 않음. `event_ref`로 inbox의 이벤트나 정의의 예약을 찾아 라우팅을 다시 하고, `task_id`와 봇이 같은 작업의 대상에 올림
- 다시 만든 작업과 출력을 `task.CheckOutput`으로 비교함. 다른 방·스레드·저장소·PR이나 지워진 출처 표시는 `place` 거부
- 워커가 작업과 출력을 함께 꾸며도 대상은 이벤트가 정한 자리로 남음
- 켜진 정의가 없는 봇은 `bot` 거부. 실행 중에 정의가 바뀌면 지금 정의의 `max_chars`와 `link_hosts`를 씀

## 방의 공개 범위

근거가 있는 Slack 답은 방의 모두가 그 근거를 볼 수 있다고 온톨로지가 답한 때만 방에 올림. 계약은 ontology의 [방 게시 확인 API](https://github.com/ai-workkit/ontology/blob/main/docs/design/authz.md#방-게시-확인-api)(ADR-0003)

1. `conversations.members`로 구성원을 끝까지 읽고, `users.info`로 봇 사용자를 뺌. 이름은 `slack:<팀>/<사용자>`이고 팀은 그 사람이 속한 워크스페이스. 게스트와 다른 워크스페이스에서 초대한 사람도 넣음
2. 구성원과 `output.v1`의 `evidence_refs`를 온톨로지 `POST /v1/authz/room-check`에 물음. 호출자 `bot-runtime`
3. 답이 200이고 `audience`가 `room`이면 작업을 부른 자리에 올림
4. 나머지는 모두 요청자에게 개인 메시지(`conversations.open`)로 보내고, 작업을 부른 자리에 「개인 메시지로 보냄」 한 줄을 남김

방에 올리지 않는 것: 볼 수 없는 구성원이 있음, 온톨로지 설정이 없음, 무응답(5초), 200이 아닌 응답, 구성원 목록이나 사용자를 읽지 못함, 구성원 200명 초과(봇 포함), 이 확인이 45초를 넘음. 이유는 활동 로그 `답을 방에 올리지 않음`에만 있고 방에는 적지 않음

- 요청자는 이벤트에서 다시 만든 작업의 `on_behalf_of`. 워커가 적은 값은 쓰지 않음
- 예약처럼 요청자가 없거나 요청자가 Slack 사용자가 아니면 올리지 않고 `audience` 거부. 담당자나 다른 사람을 골라 보내지 않음
- 개인 메시지를 열 수 없으면 `publish_refused`. 방에 올리지 않음
- 봇과의 개인 메시지(`message.im`)에서 온 작업은 확인하지 않음. 방에 요청자와 봇뿐임
- 근거가 없는 답은 온톨로지가 판단하지 않음. 도구를 쓰지 않았다고 알 수 있을 때만 그대로 방에 올림([아래](#근거를-빠뜨린-답))
- GitHub 댓글은 확인하지 않음
- 확인은 올리는 때의 구성원으로 함. 나중에 들어온 사람이 지난 글을 보는 것은 막지 못함
- 읽은 사용자는 프로세스가 끝날 때까지 기억함. 구성원 목록은 게시마다 다시 읽음
- 개인 메시지와 방의 한 줄은 `publication`의 키가 다름(`output:<task_id>`, `notice:<task_id>`). 한 줄만 실패하면 한 줄만 다시 보냄. 다시 시도해도 풀리지 않으면 답은 전달됐지만 활동은 실패로 끝남
- 200명, 5초, 45초는 설계 값이고 측정값이 아님. 온톨로지는 1,000명이면 자기 기한 3초를 넘음

### 근거를 빠뜨린 답

도구가 돌려준 객체를 워커의 코드가 모두 모았다고 알 수 없는 답은 온톨로지에 묻지 않고 요청자에게만 보냄. 모델이 답에 적은 근거는 쓰지 않음

- 워커는 도구 결과의 객체를 `evidence_refs`에 넣고, 하나도 빠지지 않았으면 `evidence_complete`를 `true`로 적음. 도구를 부르지 않은 실행도 `true`
- `true`는 지금 정의의 `kind`가 `declarative`나 `agent`일 때만 받음. 처리기와 외부 워커가 적은 값은 보지 않음
- `true`가 아닌 답은 지금 정의에 `tools`가 있거나, 출력의 `body_origins`에 `tool:<이름>`이나 `agent_sandbox`가 있으면 방에 올리지 않음. 실행하는 동안 정의에서 도구가 빠져도 출처로 걸림

| `kind` | 워커가 아는 것 | 방에 올라가는 답 |
|---|---|---|
| `declarative` | 도구를 워커가 직접 불러 결과를 모두 봄. `read_issue`는 `issue:<node_id>`, `read_pull_request`는 `pr:<저장소 node_id>#<번호>`, 온톨로지 질의는 `objects[].id`, 검색은 `results[].id` 전부를 결과에서 읽음 | 도구를 부르지 않았거나, 모든 결과에서 객체를 읽었고 온톨로지가 모두 볼 수 있다고 답함 |
| `agent` | 호출이 샌드박스 안에서 일어나 보지 못함. CLI가 표준 출력에 적은 호출은 에이전트가 고칠 수 있고, 프록시를 바로 부르면 남지 않음 | 정의에 도구가 없음 |
| `handler` | 처리기가 자기 클라이언트로 읽어 보지 못함 | 정의에 도구가 없고 처리기가 `tool:` 출처를 적지 않음 |
| `external` | 다른 저장소의 워커라 보지 못함 | 정의에 도구가 없음 |

- 객체를 읽지 못한 결과: JSON이 아니거나 잘린 본문, id가 없거나 형식이 다름, 이슈 경로로 읽은 PR(저장소의 `node_id`가 없음), id를 읽는 법이 없는 도구, 결과가 더 있다고 답한 [검색](rt-decl.md#검색). 하나라도 있으면 다 모은 것이 아님. 까닭은 선언형 워커의 로그에 남음
- 실패한 도구 호출은 상류의 글을 돌려주지 않아 근거로 세지 않음
- 등록부에 도구를 더하면 `worker/declarative/evidence.go`에 id를 읽는 법도 더함. 빠뜨리면 그 도구를 쓴 답이 방에 올라가지 않음

## 방의 끼어들기 상한

부르지 않은 글에 봇이 답하는 것(`trigger`가 `interject`)을 방마다 모든 봇을 합쳐 하루에 정한 수까지만 올림. 방과 수는 [설정 파일](rt-route.md#설정-파일)의 `interject_rooms`

| 설정 | 동작 |
|---|---|
| `interject_rooms`가 없음 | 막지도 세지도 않음. 게시기가 시작할 때 경고를 남김 |
| 방이 목록에 있음 | 그 수까지 올림. 넘으면 올리지 않고 `limit_reached` |
| 방이 목록에 없음(빈 목록 포함) | 끼어들지 않음. `limit_reached` |

- 대상은 Slack 방의 답뿐. `app_mention`, 개인 메시지, 예약, 승인 카드, GitHub 댓글은 세지도 막지도 않음
- `trigger`와 방은 게시기가 이벤트에서 다시 만든 작업의 값. 워커가 적은 값은 쓰지 않음
- 하루는 UTC. 예산과 같은 경계
- 세는 것은 `publication`의 행. 올린 글, 보내는 중인 글, 올라갔는지 모르는 글이 들어감. 보내지 않은 것이 확실하면 행이 지워져 자리가 돌아옴
- 방마다 잠근 뒤 세고 넣으므로 게시기나 봇이 여럿이어도 상한을 넘지 않음. Slack을 부르는 동안에는 잠그지 않음
- 근거 때문에 요청자의 개인 메시지로 간 답도 하나로 셈. 방에 「개인 메시지로 보냄」 한 줄이 남음
- 상한에 걸린 글은 버림. 다음 날 다시 올리지 않음. 실행은 실패로 끝나고 기록의 `bot.error_type`이 `limit_reached`, `bot.channel_id`가 그 방
- 봇은 이미 실행된 뒤라 모델 비용은 듦. 게시만 막음

## 글 검사

순서대로 적용함. 거부는 아무것도 올리지 않는 것이고, 제거는 그 자리에 「(링크 제거됨)」 같은 글을 남기고 올리는 것

| 검사 | 처리 |
|---|---|
| 정의의 `max_chars`(글자 수) | 넘으면 거부 |
| 보이지 않는 제어·서식 문자 | 지운 뒤 나머지를 검사. 비밀값을 나눠 적는 것을 막음 |
| 비밀값 형식, `password=` 같은 이름 뒤의 값 | 거부 |
| 퍼센트, 16진수, base64로 적은 비밀값 | 풀어서 찾으면 거부 |
| Markdown 이스케이프(`\_`)나 굵게·링크 표시로 나뉜 비밀값 | 이스케이프를 푼 글과 화면에 보이는 글도 같은 규칙으로 검사해 찾으면 거부 |
| 내용을 모르는 긴 인코딩 문자열 | 40자부터, URL의 `?`나 `#` 뒤는 32자부터 거부 |
| `link_hosts` 밖의 링크, `https`가 아닌 주소, 포트나 사용자 이름이 붙은 주소 | 제거. 하위 도메인은 따로 적어야 함 |
| `link_hosts` 밖 호스트의 메일 주소 | 제거. `a@evil\.example`, `a@evil_x.example`, `저장소#1@evil.example`처럼 GitHub이 메일 링크로 만드는 글을 포함 |
| 이미지 | 허용 도메인이어도 제거 |
| 멘션 | Slack의 사용자·그룹·`<!channel>` 문법은 제거. 글자로 적은 `@here`, `@channel`, `@everyone`과 GitHub의 `@이름`은 `@`만 지움. `_@이름_`처럼 앞이 `_`여도 지움 |
| 다른 Slack 방, 다른 저장소의 참조(`소유자/저장소#번호`, `소유자/저장소/issues/번호`, `/pull/번호`, `/discussions/번호`, `소유자/저장소GH-번호`, `@SHA`, 링크) | 제거. GitHub 글은 이스케이프를 섞어 적은 `소유자/저장소\#번호`와 앞뒤에 강조 표시가 붙은 `_소유자/저장소@SHA_`도 제거 |
| 포크 참조 | GitHub 글의 `소유자@SHA`는 제거. `소유자#번호`는 `소유자 #번호`로 띄워 이 저장소의 번호로 바꿈. `PR#12` 같은 글이 흔해 지우지 않음 |
| HTML, 문자 엔티티 | 글자 그대로 보이게 바꿈 |
| 서비스 상한(Slack 40,000자, GitHub 65,536자) | 바꾼 뒤의 길이가 넘으면 거부 |

- GitHub 글은 코드 블록과 인라인 코드 안을 바꾸지 않음. 비밀값은 코드 안에서도 찾음
- 수식은 코드로 보지 않고 멘션, 참조, 주소를 지움. GitHub이 수식 안에서 멘션과 참조를 찾아 링크로 만들기 때문임
  - 대상은 언어가 `math`인 코드 블록과, 한 줄에서 `` $` ``로 열고 `` `$ ``로 닫은 구간. 구간 사이의 글과 다른 인라인 코드도 GitHub이 같은 수식으로 읽음
  - 수식 안에서는 허용한 주소도 지움. 링크가 되지 않고 주소 안의 멘션과 참조가 링크가 됨
  - 구간은 글자만 보고 정함. `` a$`@이름`$ ``처럼 GitHub이 수식으로 읽지 않는 글에서도 코드 안의 `@`가 지워질 수 있음
- `소유자/저장소GH-번호`는 대소문자를 구분하지 않음. `docs/high-1.md`처럼 `gh-숫자`가 든 경로도 GitHub이 `docs/hi`의 이슈로 읽을 수 있어 제거함. 인라인 코드로 적으면 남음
- GitHub 글은 바꾼 뒤 Markdown으로 다시 해석해 링크, 이미지, HTML, 멘션, 다른 저장소 참조가 남았으면 `residue` 거부. 참조형 링크(`[글][a]`)가 여기에 걸림. 이스케이프와 엔티티를 푼 글에서도 같은 것을 찾음
- GitHub 글의 맨 주소는 다음 공백이나 `<`까지를 한 구간으로 검사함. `https`의 대소문자는 구분하지 않음
  - 허용하는 글자는 RFC 3986의 글자에서 대괄호를 뺀 것, `"`, 공백이 아닌 ASCII 밖의 글자. `|`, `>`, `]`, `` ` ``, `\`처럼 다른 글자가 구간 안에 섞이면 구간을 모두 지움. `[글](주소)`와 `<주소>`의 주소도 같은 글자만 받음
  - 구간 끝에 붙은 문장 부호는 주소로 보지 않고 남김
  - 공백 없이 쓴 표의 칸(`|주소|설명|`)이나 `[주소]를`처럼 허용하지 않는 글자 뒤에 글이 붙으면 그 글도 함께 지워짐
- `github.com` 주소는 `//`가 있으면 제거하고 `%2F`를 `/`로 보지 않음. 브라우저가 `..`을 푼 결과와 같게 하기 위함
- GitHub은 링크가 되지 않은 괄호나 코드 표시 뒤까지 주소로 읽음. 허용한 주소가 호스트로 끝나면 `/`를 붙이고, 주소 뒤에 코드나 `/..`이 붙으면 띄움
- 짝이 없는 `` ` ``, 여러 줄에 걸친 인라인 코드, 표의 줄처럼 보이는 곳에서 `|`가 든 인라인 코드는 `` ` ``를 이스케이프하고 보통 글로 검사함. GitHub이 코드의 경계를 다르게 볼 수 있는 자리임
- GitHub 규칙은 강조 표시, 이스케이프, 경계 글자를 앞뒤와 안쪽에 넣은 글과 조각을 무작위로 이은 글을 `POST /markdown`(gfm)으로 그려 확인함. GitHub이 그리는 방식을 바꾸면 다시 확인해야 함
- 32, 40, 64자 16진수는 커밋, trace id, 해시로 보고 통과시킴. 그 길이에 맞춘 16진수 값은 비밀값 형식으로 풀리지 않는 한 찾지 못함
- 오류 문구에 본문의 값을 넣지 않음. 문구가 Temporal 이력에 남음
- 40자와 32자는 설계 값이고 측정값이 아님

### Slack 요청

- `unfurl_links`, `unfurl_media`, `link_names`를 `false`로, `parse`를 `none`으로 보냄. 미리보기는 사람이 누르지 않아도 주소로 요청을 보내므로 비밀값을 붙인 주소가 그대로 새어 나감
- 검사가 만든 링크 밖의 `<`, `>`, `&`는 모두 이스케이프함

## 승인된 리뷰

`publish.approved`가 게시 전에 확인하는 것

1. 봉투의 서명, 만료, 승인 시각부터 30분 상한, 카드 해시, `(action, version)`. bot-approval의 `signature.Verifier`를 씀
2. 액션이 `post_review_comment`이고 봇의 켜진 정의가 `actions`에 갖고 있음
3. 승인자. `task.CheckApprovers`가 외부 글을 읽은 실행의 규칙으로 봄
4. `pr`이 문서의 `target`과, `head_sha`가 `bound_sha`와 같음. 리뷰의 `commit_id`는 `bound_sha`
5. 첨부가 `comments` 하나이고 크기와 SHA-256이 문서와 같음. 줄 지적 30개까지, 모르는 필드가 있으면 거부
6. 제안한 실행을 부른 PR과 문서의 PR이 같음. 작업(`Approved.Task`)을 비울 수 있는 것은 GitHub Actions에서 도는 봇뿐이고, 이때는 서명 전에 확인하는 `pr_of_run` 규칙만 남음
7. 요약과 줄 지적마다 글 검사. 링크는 `github.com`의 같은 저장소만
8. `Blocks.CheckApproval`

- 올린 뒤 리뷰를 다시 읽어 상태, 커밋, 요약, 줄 지적 수를 비교함. 다르면 `publish_readback`, 읽지 못하면 `publish_unconfirmed`
- 허용하는 액션과 버전은 `publish.ReviewDefinition`에 고정함. 발급 쪽이 보낸 정의를 쓰면 카드에 보인 설명과 실행이 달라질 수 있음. `registry/actions.json`의 버전과 다르면 `TestReviewDefinition_Registered`가 실패하고, 그때 두 곳을 함께 고침
- 첨부는 GitHub 리뷰 생성 API의 `comments` 배열 JSON. 필드는 `path`, `start_line`, `start_side`, `line`, `side`, `body`

### 승인 문서를 받는 길

`Approved.ProposalID`가 있으면 게시기가 승인 문서를 DB의 `approval_document`에서 읽음. 봉투를 직접 넘기는 `Approved.Envelope`과 함께 쓸 수 없음

1. `publish.decision`이 온톨로지에서 `approved`를 읽으면 제안 ID를 표에 넣음
2. 관문이 2초마다 답이 없는 행의 ID로 bot-approval의 `GET /v1/approvals/{id}/envelope`를 불러 봉투나 끝난 이유를 채움
3. 다음 `publish.decision`이 봉투가 온 것을 보고 끝남. 결과에는 있다는 표시만 있고 봉투는 없음
4. `publish.approved`가 표의 봉투를 읽어 위의 확인을 모두 거침. 봉투의 `proposal_id`가 부른 제안과 다르면 거부

| 안 | 판단 |
|---|---|
| 워커나 게시기가 승인 게이트를 부름 | 쓰지 않음. 그 API의 `runtime` 키로는 아무 Slack 사용자의 클릭이나 만들 수 있음 |
| 관문이 Temporal 활동으로 돌려줌 | 쓰지 않음. 관문에 Temporal 접속과 페이로드 키가 생기고 봉투가 실행 이력에 남음 |
| 관문이 문서를 내주는 HTTP 주소를 엶 | 쓰지 않음. 키 하나와 서비스 사이의 연결이 새로 생김 |
| DB의 표로 넘김(채택) | 이미 있는 두 역할의 DB 접속과 관문의 키만 씀 |

- 이 길로 관문이 하는 일은 승인 문서 읽기 하나. 요청에서 받는 것은 형식을 표의 `CHECK`로 확인한 제안 ID뿐이고, 경로는 코드에 고정함
- 관문은 표에 봉투를 넣기만 하고 읽지 못함. 부탁은 게시기만 만들고, 게시기는 봉투를 써넣지 못함
- 관문이나 DB가 봉투를 바꿔도 게시기의 서명 확인에 걸림. 막을 수 있는 것은 게시뿐임

| 승인 게이트의 답 | 처리 |
|---|---|
| 200 | 봉투를 바이트 그대로 채움. 비었거나 16KiB를 넘으면 오류 |
| 409 `not_signed` | 다음에 다시 읽음 |
| 400 `bad_request`, 404 `unknown_proposal`·`no_envelope`, 410 `expired` | 이유를 채움. 실행은 `decision_document`로 끝남 |
| 503, 연결 실패, 그 밖. `code`가 없는 404(API가 꺼짐)도 같음 | 로그를 남기고 다시 읽음. 이어지면 간격을 1분까지 늘림 |

- 봉투에는 이유와 인자가 있어 로그와 오류에 적지 않음
- 게시기가 부탁한 지 1시간이 지난 행을 10분마다 지움. 봉투는 승인 뒤 30분 안에 만료됨
- 2초, 1분, 10분은 설계 값이고 측정값이 아님

## 승인 카드

승인 게이트가 접수 응답으로 준 `message`를 승인 방(`PUBLISHER_APPROVAL_CHANNEL`)에 `approval` 앱으로 올림. 게이트는 다른 앱에서 온 버튼을 거부함

- 디스패처가 온톨로지에서 받은 `message`와 자기가 낸 제안의 내용(액션, 버전, 대상, 인자, 이유, 묶인 커밋, 첨부의 해시)을 [제출 결과](rt-propose.md#결과)에 담고, 워크플로가 그대로 넘김
- 게시기는 `message`를 믿지 않음. 제안의 내용과 bot-approval에 고정된 액션 정의로 카드를 다시 만들어 글자 하나라도 다르면 `card` 거부
  - 버튼 값의 카드 해시는 화면에 보인 내용의 해시가 됨. 워커가 다른 제안의 버튼을 붙이면 게시기가 거부하고, 제안의 내용을 통째로 꾸미면 게이트가 `card_mismatch`로 거부함
- 카드 해시에 들지 않는 요청자는 온톨로지의 제안 상태 API가 준 `on_behalf_of`(빈 글자면 `requested_by`)와 견줌. 다르거나 제안한 봇이 작업의 봇이 아니면 `card` 거부. 작업의 요청자는 `slack:<팀>/<사용자>`라 카드의 `person:<id>`와 바로 견줄 수 없음
  - 모르는 제안이거나 온톨로지가 두 값을 주지 않으면 `card` 거부. 확인하지 못한 요청자를 승인자에게 보이지 않음. 온톨로지가 잠시 답하지 못하면 다시 시도함
  - 배포 순서: 두 값을 주는 온톨로지를 먼저, 게시기를 나중에. 거꾸로 하거나 온톨로지만 되돌리면 승인 카드가 올라가지 않고, 접수된 제안은 기한까지 기다리다 실패함
- 필요한 승인 수와 기한은 `message`의 값을 형식만 보고 씀. 게이트는 카드의 요청자, 승인 수, 기한을 읽지 않고 접수 때 저장한 값으로 판단함
- 작업은 다른 활동처럼 inbox의 이벤트나 예약에서 다시 확인하고, 액션은 봇의 켜진 정의의 `actions`에 있어야 함
- 카드의 글에서 비밀값과 인코딩된 긴 문자열을 찾으면 거부. 카드는 고칠 수 없어 지우고 올리지 않음
- 무승인 동작 권한을 회수한 봇의 카드는 올리지 않음. 카드 게시에는 사람의 승인이 없음
- 제안마다 한 번. 키는 `card:<proposal_id>`
- 방, `approval` 앱의 토큰, 온톨로지가 설정에 없으면 `publish_refused`. 다른 앱이나 작업의 방으로 올리지 않음

## 예산 알림

워커가 `budget_notice`에 남긴 초과를 알림 방(`PUBLISHER_NOTICE_CHANNEL`)에 `notify` 앱으로 올림. 시작할 때와 그 뒤 1분마다 `budget.Daily.SendNotices`를 부름

- 글에는 봇 id, 정의의 `owner`, UTC 날짜, 이유만 있음. 봇, 날짜, 이유마다 한 번([규칙](rt-budget.md#워커에-연결하는-방법))
- 하루 비용 상한의 [자동 멈춤](rt-killswitch.md#하루-비용-상한-자동-멈춤)도 이 알림으로 알림
- 알림 행은 모델을 부르는 워커가 넣음. 봇 id가 정의의 id 형식이 아니거나 모르는 이유면 올리지 않고 오류 로그를 남김
- 방은 하나. 담당 팀마다 다른 방으로 나누지 않고 글에 담당을 적음
- 보내지 못하면 다음 차례에 다시 보냄. `publication`을 쓰지 않아, 결과를 모르는 실패 뒤에는 같은 알림이 두 번 올라갈 수 있음
- 봇의 게시가 아니라 무승인 동작 권한을 회수한 봇의 알림도 올림
- 방을 비우면 올리지 않고 시작할 때 경고를 남김. 나중에 방을 정하면 쌓인 알림이 모두 올라감. 지난 알림이 필요 없으면 먼저 `UPDATE budget_notice SET sent_at = now() WHERE sent_at IS NULL`
- 1분은 설계 값이고 측정값이 아님

## 버튼의 결과

관문이 `button_reply`에 넣은 승인 버튼의 결과를 1초마다 읽어 누른 사람에게 보냄. 규칙과 주소 확인은 [버튼 계약](rt-slack-interact.md#누른-사람에게-보이는-결과)

- 봇의 게시가 아니라 `publication`과 글 검사를 거치지 않음. 글은 코드에 적은 것뿐

## 리뷰 id의 기록

`publish.approved`가 실행 기록에 더하는 속성. ontology의 `review_of_pr` 규칙은 이 id와 제안으로 `dismiss_review_comment`의 리뷰를 확인함

| 속성 | 값 |
|---|---|
| `bot.external_ref` | 올린 리뷰의 id. 규칙이 `review_id`와 글자 그대로 비교하므로 문자열. bot-guard의 실행 기록과 같은 이름이고 bot-record 스키마에는 없음 |
| `bot.proposal_id` | 승인 문서의 `proposal_id` |

```go
err := runrecord.Execute(ctx, t, func(ctx workflow.Context) (jsontext.Value, error) {
	var receipt publish.Receipt
	err := workflow.ExecuteActivity(ctx, publish.ApprovedActivity, approved).Get(ctx, &receipt)
	return receipt.Run, err
})
```

- 다시 읽기에 실패하면 오류 details로 넘김. 다음 시도가 리뷰를 읽기 전에 멈춰도 같음. 리뷰는 올라가 있으므로 실패한 실행의 기록에도 id가 남음
- 이미 올린 제안을 다시 부르면 `publication`의 id를 같은 속성으로 넘김
- 올리지 못했거나 올렸는지 모르면 넘기지 않음. 올린 뒤 `publication`에 남기지 못한 때는 `publish_unknown`의 문구에만 id가 있음

### 온톨로지의 Execution

다시 읽기까지 끝난 리뷰와 올리지 않기로 확정한 리뷰는 게시기가 온톨로지의 `POST /v1/proposals/{id}/executions`(ontology `docs/design/proposals.md`)에 보냄. 온톨로지가 `Execution` 객체를 만들고, `review_of_pr` 규칙이 그 `external_ref`로 되돌릴 리뷰를 찾음

| 게시의 결과 | 보내는 값 |
|---|---|
| 다시 읽은 것이 보낸 것과 같음 | `succeeded`, `readback_ok` |
| 다시 읽은 것이 다름 | `failed`, `readback_mismatch`. 활동은 그대로 `publish_readback`으로 끝남 |
| 서명을 확인한 뒤의 거부(`publish_rejected`) | `failed`, `publish_<규칙>`. 활동은 그대로 `publish_rejected`로 끝남 |
| GitHub이 거부해 올라가지 않음(`publish_refused`) | `failed`, `publish_refused` |
| 올렸는지 모름, 다시 읽지 못함, 다시 시도할 실패 | 보내지 않음. 확정하지 못한 실행임 |

- `<규칙>`은 `bot`, `place`, `revoked`, `approval`, `attachment`, `secret`, `encoded`, `length`, `residue`. 온톨로지는 이유의 형식만 봄. `readback_`으로 시작하는 이유는 온콜을 부르므로 쓰지 않음
- `external_ref`는 리뷰 id. 올리지 않았으면 빈 값. `nonce`와 `key_id`는 검증한 승인 문서의 값, `executor_version`은 `PUBLISHER_BUILD_ID`
- 정의의 실행기인 `publisher` 이름으로 서명함. 방의 공개 범위를 묻는 `bot-runtime` 키로는 온톨로지가 받지 않음
- 연결 실패, 5xx, 429는 다시 시도함. 리뷰는 다시 올리지 않고 다시 읽은 뒤 결과만 보냄. 온톨로지는 같은 `nonce`, 결과, id를 한 번만 기록함
- 끝내 남기지 못하면 `publish_unrecorded`. 문구에 리뷰 id, 다시 읽은 결과, 온톨로지의 오류 코드가 있음. 기다리는 사이 승인이 만료되면 `publish_unconfirmed`로 끝남
- 키가 없는 게시기는 보내지 않고 시작할 때 경고를 남김

올리지 않은 것을 남기는 이유와 순서

- 온톨로지는 `approved`인 제안을 기한 없이 세고 PR 하나에 끝나지 않은 제안을 하나만 받음. 남기지 않으면 그 PR의 다음 리뷰 제안이 계속 거부됨
- 남기기 전에 `publication`에 `refused` 행을 넣어 게시를 막음. 결과를 보내다 실패해 다시 시도하는 사이 차단이 풀려도 올리지 않고 같은 결과만 다시 보냄. 온톨로지가 `failed`로 끝낸 제안의 리뷰가 올라가는 것을 막음
- 이미 올렸거나 올렸는지 모르는 제안은 행이 있어 막지 못하고, 실패로 남기지도 않음
- 남기지 못하면 종류는 거부의 것 그대로이고 연결 실패, 5xx, 429만 다시 시도함. 문구에 온톨로지의 오류 코드가 붙음
- 한 번 막은 제안은 까닭을 고쳐도 올릴 수 없음. 새로 제안해야 함

그래도 `approved`로 남는 제안

- 승인 문서를 받지 못했거나 서명이나 기한이 틀림. `nonce`를 믿을 수 없어 보낼 수 없음
- 게시기에 온톨로지의 `publisher` 키가 없음. 올린 리뷰도 같음
- 올렸는지 모르거나 다시 읽지 못함, 열 번(4분쯤)을 시도해도 보내지 못함(속도 제한, DB나 온톨로지 장애)
- 문서를 기다리는 동안 봇이 차단되거나 실행이 취소됨. `publish.approved`를 부르지 않음
- 이런 제안이 있는 PR의 다음 리뷰 제안은 온톨로지가 `limit:per_target_open_proposals`로 거부함. 온톨로지에 만료를 기록하는 쪽이 생길 때까지 사람이 정리해야 함

## 한 번만 올리기

- 보내기 전에 `publication`에 행을 넣음. 키는 `output:<task_id>`, `notice:<task_id>`, `card:<proposal_id>`, `proposal:<proposal_id>` 가운데 하나이고 승인 문서의 `nonce`도 고유함. 행을 넣은 시도만 보냄
- Slack과 GitHub의 게시 API에는 중복을 막는 키가 없음. 응답을 받지 못하면 올라갔는지 알 수 없으므로 다시 보내지 않고 사람이 확인함

| 결과 | 행 | 다음 시도 |
|---|---|---|
| 올림 | `external_ref`와 `sent_at`을 채움 | 보내지 않고 같은 `Ref`를 돌려줌. 리뷰는 다시 읽기만 함 |
| 리뷰를 올렸지만 다시 읽지 못함(4xx, 5xx, 연결 실패) | 위와 같음 | 위와 같음. 다시 시도하는 실패는 아래 「다시 읽기의 실패」 |
| 보내지 않은 것이 확실함(보내기의 연결 실패, 속도 제한, 4xx, `audience` 거부) | 지움 | 다시 보낼 수 있음 |
| 승인된 리뷰를 올리지 않기로 확정함(서명을 확인한 뒤의 거부, 다시 시도하지 않는 4xx) | `refused`에 이유를 채움 | 올리지 않음. `publish_rejected` |
| 모름(보내기의 5xx, 응답 끊김, 도중에 죽음, 기록 실패) | `external_ref`가 빈 채로 남김 | `publish_unknown` |

- 올린 뒤 DB가 끊기면 같은 시도 안에서 2분까지 1초마다 다시 남김. 그래도 남기지 못하면 기록 실패.
- 올리기 전에 DB가 끊기면 활동을 다시 시도함. 마지막 시도는 처음부터 4분쯤 뒤. 2분과 4분은 DB의 주 노드가 바뀌는 동안을 넘기려고 잡은 값이고 측정값이 아님(#44)
- 결과를 모르는 행은 방이나 PR을 보고 정리함. 올라가 있으면 `external_ref`와 `sent_at`을 채우고, 없으면 행을 지운 뒤 활동을 다시 부름

```sql
SELECT key, bot_id, claimed_at FROM publication WHERE external_ref IS NULL AND refused IS NULL AND claimed_at < now() - interval '10 minutes';
```

## 오류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `publish_rejected` | 검사에 걸림. 문구에 규칙 이름이 있음 | 안 함. 승인된 리뷰는 결과를 온톨로지에 남길 때까지 함 |
| `publish_refused` | Slack이나 GitHub이 보내기를 거부함(권한 없음, 없는 방, diff 밖의 줄). 올라간 것이 없음 | 위와 같음 |
| `publish_not_sent` | 보내지 못함. 속도 제한 포함 | 함 |
| `publish_unknown` | 올라갔는지 모름 | 안 함 |
| `publish_readback` | 올린 리뷰가 보낸 것과 다름 | 안 함 |
| `publish_unconfirmed` | 리뷰를 올렸지만 다시 읽지 못함. 문구에 리뷰 id가 있음 | 실패에 따라 다름 |
| `publish_unrecorded` | 리뷰를 올렸지만 온톨로지에 결과를 남기지 못함. 문구에 리뷰 id가 있음 | 연결 실패, 5xx, 429만 함 |
| `publish_unavailable` | 게시 전의 DB, GitHub, 온톨로지 읽기 실패 | 함 |
| `limit_reached` | [방의 끼어들기 상한](#방의-끼어들기-상한)에 닿았거나 끼어들기를 허용하지 않은 방 | 안 함 |

`publish.decision`의 종류

| 종류 | 뜻 | 재시도 |
|---|---|---|
| `decision_pending` | 제안이 아직 끝나지 않음 | 함 |
| `decision_unavailable` | 응답 없음, 5xx, 429, 408. 승인 문서 표를 읽지 못함 | 함 |
| `decision_refused` | 그 밖의 4xx와 리다이렉트. 404는 온톨로지가 모르는 제안 | 안 함 |
| `decision_answer` | 모르는 상태이거나 다른 제안의 답 | 안 함 |
| `decision_document` | 승인됐지만 승인 게이트가 문서를 내주지 않음. 문구에 게이트의 코드가 있음 | 안 함 |
| `decision_unconfigured` | 게시기에 온톨로지 설정이 없음 | 안 함 |
| `bot_blocked` | 기다리는 동안 봇이 차단됨 | 안 함 |

- 속도 제한은 429, 403(`Retry-After`, 남은 수 0, secondary rate limit), Slack의 `ratelimited`. 서비스가 알려 준 시간 뒤에 다시 시도함. 알려 주지 않으면 재시도 정책의 간격
- 최대 6회 시도, 한 번에 3분까지

### 다시 읽기의 실패

| 다시 읽기의 응답 | 재시도 |
|---|---|
| 404 | 함. 올린 직후에는 잠시 뒤 풀릴 수 있음 |
| 속도 제한, 401, 5xx, 연결 실패 | 함 |
| 권한 없는 403, 422 같은 나머지 4xx | 안 함 |

- 어느 쪽이든 끝내 읽지 못하면 `publish_unconfirmed`. 리뷰가 이미 있으므로 다시 승인하지 않고 문구의 id로 PR의 리뷰를 확인함
- 올린 리뷰의 id와 기록은 활동의 heartbeat로 다음 시도에 넘김. 기다리는 사이 승인이 만료되거나 권한이 회수되면 리뷰를 읽지 못하고 끝나지만, 이때도 `publish_rejected` 대신 `publish_unconfirmed`이고 id가 남음

## 설정

환경 변수는 README의 [게시기](../../../README.md#게시기). 정의, 설정, 승인 키는 시작할 때 한 번 읽음. 게시 토큰은 요청마다 파일을 다시 읽어 재시작 없이 교체됨

## 권한

| 대상 | 권한 |
|---|---|
| `publication` | `SELECT`, `INSERT`, `UPDATE`, `DELETE` |
| `inbox`, `bot_block` | `SELECT` |
| `budget_notice` | `SELECT`, `UPDATE (sent_at)` |
| `button_reply` | `SELECT`, `DELETE` |
| `approval_document` | `SELECT`, `INSERT (proposal_id)`, `DELETE` |
| Slack 봇 토큰 | `chat:write`. `chat`, `notify` 앱은 방의 구성원과 개인 메시지에 `channels:read`, `groups:read`, `users:read`, `im:write`도 |
| 온톨로지 | 호출자 `bot-runtime`의 키. `POST /v1/authz/room-check`와 `GET /v1/proposals/{id}/status`를 부름 |
| GitHub 토큰 | 이슈와 PR의 쓰기 |

## 안전장치별 테스트

| 안전장치 | 테스트 |
|---|---|
| 서명 없는 게시 액션 거부 | `TestPublishApproved_Unsigned`, `TestPublishApproved_Vectors`(공용 벡터 59개) |
| 만료 상한과 `(action, version)` 목록 | `TestNewVerifier`, `TestReviewDefinition_Registered` |
| 다른 방·PR 거부 | `TestPublishOutput_OtherPlace`, `TestPublishOutput_Schedule`, `TestPublishApproved_PullRequestOfRun` |
| 허용 도메인 밖 링크, 이미지, 멘션, 참조 제거 | `TestCheck_Slack`, `TestCheck_GitHub`, `TestCheck_GitHubEvasion`, `TestCheck_GitHubResidue`, `FuzzCheck_Slack` |
| 비밀값과 인코딩된 긴 문자열 거부 | `TestCheck_Secrets`, `TestCheck_NotSecrets`(흔한 긴 글자는 통과) |
| 길이 상한 | `TestCheck_Length` |
| 미리보기 끄기 | `TestSlack_Request` |
| 승인 카드가 제안의 내용과 같음 | `TestPublishCard_Forged`, `TestCardDefinitions_Registered` |
| 승인 카드의 요청자와 제안한 봇이 접수된 제안과 같음. 확인하지 못하면 올리지 않음 | `TestPublishCard_Requester`, `TestPublishCard_RequesterBot`, `TestPublishCard_RequesterUnavailable` |
| 승인 카드의 앱, 방, 봇의 액션, 비밀값, 제안마다 한 번 | `TestPublishCard`, `TestPublishCard_Refuses`, `TestSlackRoom`(`cmd/publisher`) |
| 예산 알림의 앱, 방, 글의 형식, 실패한 알림을 다시 보냄 | `TestPostNotice`, `TestPostNotice_Refuses`, `TestPostNotice_Postgres`(통합), `TestRun_SendsNotices`(통합, `cmd/publisher`) |
| 멈출 때 보내던 알림을 끝냄 | `TestRepeat`(`cmd/publisher`) |
| 방의 모두가 볼 수 있을 때만 방에 올림. 확인하지 못하면 요청자에게만 | `TestPublishOutput_Audience`, `TestPublishOutput_AudienceUnknown`, `TestOntology`(`cmd/publisher`) |
| 확인하지 않는 답 | `TestPublishOutput_AudienceSkipped` |
| 도구가 돌려준 객체를 다 모았다고 알 수 없는 답을 방에 올리지 않음 | `TestPublishOutput_UnlistedReads`, `TestRun_CollectsEvidence`와 `TestRun_EvidenceStaysUnknown`(`worker/declarative`), `TestRun_EvidenceUnknownWithTools`(`worker/agent`) |
| 요청자가 없으면 거부하고 받을 사람을 고르지 않음 | `TestPublishOutput_AudienceWithoutRequester` |
| 개인 메시지와 방의 한 줄을 한 번씩만 보냄 | `TestPublishOutput_Audience`, `TestPublishOutput_AudienceRetries` |
| 1회 실행 | `TestPublishApproved_Once`, `TestPublishApproved_NonceOnce`, `TestOnce_Outcomes`, `TestOnce_RecordsAfterCancel`, `TestOnce_OneClaims`(통합), `TestPublishApproved_NonceOncePostgres`(통합), `TestPublishOutput_Postgres`(통합) |
| DB가 끊겼다 돌아와도 올린 결과를 남기고, 올리지 않은 답을 버리지 않음 | `TestOnce_RecordsAfterOutage`, `TestOnce_OneClaims`(통합), `TestOptions_OutlastsOutage`, `TestFaults`(통합, `tests/chaos`) |
| 표의 승인 문서도 서명, 제안 ID, 첨부를 확인하고 한 번만 올림 | `TestPublishApproved_FromDocuments` |
| 승인된 뒤에만 문서를 부탁하고, 문서가 올 때까지 다시 읽음 | `TestDecisions_Document` |
| 관문이 문서를 다시 읽거나 게시기가 써넣지 못함, 제안 ID의 형식 | `TestStore`, `TestStore_Roles`(통합, `publish/document`) |
| 관문이 읽는 경로와 호출자, 끝난 답과 다시 읽을 답 | `TestDocuments_Fetch`(`gateway/slack/approvalgate`), `TestFillDocuments_Backoff`, `TestLoadConfig_Documents`(`cmd/gateway`) |
| 첨부 해시와 개수 | `TestPublishApproved_Attachment`, `TestPublishApproved_Rules` |
| 올린 리뷰의 id를 실행 기록에 남김. 다시 읽기에 실패한 실행도 같음 | `TestPublishApproved_RecordsReviewID` |
| 온톨로지에 남긴 id가 올린 리뷰의 id와 같음. 확정한 결과만 보냄, 남기지 못하면 성공으로 끝내지 않음 | `TestExecutions_ReviewID`, `TestExecutions_OnlySettled`, `TestExecutions_Failures`, `TestExecutions_MismatchRetried`, `TestNewExecutions`, `TestExecutions`(`cmd/publisher`) |
| 다시 읽기 | `TestGitHub_Readback`, `TestPublishApproved_ReadbackMismatch` |
| 올리지 않은 것을 실패로 남기고, 남긴 뒤에는 까닭이 없어져도 올리지 않음 | `TestExecutions_Refused`, `TestExecutions_RefusedRetried`, `TestOnce_Refuse`(통합) |
| 올라갔는지 모르거나 다시 시도할 실패를 실패로 남기지 않음 | `TestExecutions_NotRefused`, `TestExecutions_OnlySettled`, `TestRefusalOf_Unknown` |
| 다시 읽기의 실패를 보내기의 거부와 나눔 | `TestPublishApproved_ReadbackFailure`, `TestPublishApproved_ReadbackRecovers`, `TestPublishApproved_PostRefused` |
| 올린 뒤의 시도가 막혀도 리뷰 id를 남김 | `TestPublishApproved_BlockedAfterPost`, `TestPublishApproved_HeartbeatTemporal`(통합) |
| 속도 제한 | `TestSlack_Failures`, `TestGitHub_Failures`, `TestActivities_ErrorTypes` |
| 봇 여럿의 끼어들기를 방마다 합쳐 막음. 부른 답과 다른 방은 관계없음 | `TestPublishOutput_InterjectLimitCountsAllBots`, `TestPublishOutput_InterjectRoomNotAllowed`, `TestPublishOutput_InterjectUnconfigured` |
| 동시 게시, 날짜 경계, 실패한 글의 자리 | `TestOnce_InterjectLimit`(통합), `TestPublishOutput_InterjectConcurrent`, `TestPublishOutput_InterjectFailures` |
| 권한 회수 | `TestPublishOutput_ChecksBody`, `TestPublishApproved_BotAndRevoked`, `TestPublishOutput_Postgres`(통합) |

## 남은 것

- 사람 한 명에게 가는 승인 요청, 리뷰 댓글, 알림을 합친 하루 예산(#35의 추가 요구사항)
- 상한에 닿은 방의 실행을 시작하지 않아 모델 비용을 아끼는 일
- 도구를 쓰는 에이전트와 처리기의 답을 방에 올리는 일. 에이전트는 bot-guard 프록시가 부른 도구와 객체를 워커에 알려 줘야 하고, 처리기는 런타임이 주는 도구 클라이언트가 있어야 함
- 등록부의 도구를 거치지 않고 읽은 글. 샌드박스 정책이 열어 준 파일과 도메인, 처리기가 자기 클라이언트로 읽고 출처를 적지 않은 글은 게시기가 알지 못함
- 카드에 적힌 필요한 승인 수와 기한이 접수한 값과 같은지 확인하는 일
- 실제 온톨로지에 실행 결과를 남기는 일은 확인하지 못함. 온톨로지가 `post_review_comment` 제안을 아직 접수하지 않아(`gate:bound_sha_unsupported`) 남길 제안이 없음
- 워커가 예약 시각을 꾸미면 새 `task_id`가 되어 예약의 방에 한 번 더 올릴 수 있음. 방은 바뀌지 않음
- `head_sha`가 PR의 지금 head인지는 서명 전에만 확인함. 서명 뒤 새 커밋이 올라오면 리뷰는 승인한 커밋에 달림
- `dismiss_review_comment` 실행. `registry/actions.json`에는 있고 게시기에는 없음
- 두 번 겹쳐 인코딩한 비밀값, 형식이 알려지지 않은 짧은 비밀값은 찾지 못함

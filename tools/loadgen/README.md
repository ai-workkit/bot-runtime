# loadgen

로컬 관문에 합성 이벤트를 보내 ack 지연과 재전송 중복을 재고(#12), 부하용 봇 정의를 만든다(#43). 측정 결과는 `docs/measurements/`에 적는다.

## 관문 부하

관문은 고치지 않는다. 도구가 Slack으로 나가는 프록시(`HTTPS_PROXY`)가 되어 `slack.com`과 Socket Mode 연결을 직접 받고, 관문은 도구가 만든 일회용 인증서를 `SSL_CERT_FILE`로 믿는다.

```sh
# 1. inbox를 읽을 수 있는 역할(bot_dispatcher나 DB 소유자)로 도구를 먼저 띄운다
PGHOST=127.0.0.1 PGPORT=<포트> PGDATABASE=<DB> PGUSER=bot_dispatcher PGPASSFILE=<파일> \
  go run ./tools/loadgen gateway -dir /tmp/loadgen-1 -url http://127.0.0.1:20080 | tee result.jsonl

# 2. 다른 터미널에서 관문을 띄운다. gateway.env에 없는 값(DB, Jira, OTLP, GATEWAY_LISTEN)은 README.md 「관문」대로 준다
#    gateway.env를 읽은 셸에서는 모듈을 내려받지 못하므로 빌드를 먼저 한다
go build -o /tmp/gateway ./cmd/gateway && . /tmp/loadgen-1/gateway.env && /tmp/gateway
```

- 관문의 주소, 프록시 주소(`-listen`), `PGHOST`는 루프백 IP만 받는다. `localhost` 같은 이름도 받지 않는다. 프록시는 가짜 Slack 말고는 어디로도 연결하지 않는다
- `-dir`은 없는 폴더여야 한다. 안의 토큰과 비밀값은 실행마다 새로 만든 가짜라 실제 값을 쓰지 않는다. 도구를 다시 띄우면 관문도 새 폴더의 `gateway.env`로 다시 띄운다
- Slack과 GitHub에 함께 보낸다. `-conns`(기본 `16,64`)는 출처마다 답을 기다리는 요청 수다. GitHub은 HTTP 연결 수와 같고, Slack은 관문이 연 연결 하나에 함께 떠 있는 envelope 수다
- 보내는 쪽은 저마다 답을 받은 뒤 다음을 보내고, 10건 가운데 1건은 바로 앞의 것을 같은 키와 같은 본문으로 다시 보낸다
- 연결 수마다 `-dur`(30초)씩 `-runs`(3)번 되풀이한다

출처와 회차마다 JSON 한 줄을 낸다.

| 필드 | 뜻 |
|---|---|
| `acks`, `resent`, `fails` | ack 수(재전송 포함), 그 가운데 재전송, 기한(Slack 3초, GitHub 10초) 안에 ack를 받지 못한 요청 |
| `ack_per_s`, `p50_ms`, `p99_ms`, `max_ms` | 초당 ack와 지연. 백분위는 nearest-rank. ack가 없으면 지연을 적지 않음 |
| `rows` | 이 회차가 만든 inbox 행 |
| `extra_rows` | 같은 키로 늘어난 행. 0이어야 함 |
| `lost` | ack했지만 저장한 행이 없는 키. 0이어야 함 |

- 종료 코드: 0 완료, 1 재지 못했거나 `fails`, `extra_rows`, `lost` 가운데 0이 아닌 결과가 있음(결과는 그대로 냄), 2 인자 오류
- 관문의 CPU와 RSS는 재지 않는다
- 답을 받아야 다음을 보내므로 관문이 멈춘 동안에는 요청도 준다. 정한 속도로 보낼 때보다 지연이 작게 나올 수 있다
- 본문은 1KB가 안 된다. 실제 GitHub 웹훅은 더 커서 저장이 더 걸릴 수 있다
- Jira로는 보내지 않는다

## 합성 정의

```sh
go run ./tools/loadgen bots -out /tmp/load-bots -count 300
go run ./cmd/botdef lint /tmp/load-bots/bots
```

- `bots/`에 켜진 정의(선언형, 처리기, 에이전트를 차례로)와 `runtime.yaml`을, `settings.json`에 디스패처 설정을 쓴다
- 선언형과 에이전트는 Slack 방을, 처리기는 GitHub 저장소를 하나씩 갖는다. 관문 부하에 같은 수를 `-bots 300`으로 주면 이벤트가 모든 정의에 고르게 가고, 이벤트 하나는 정의 하나에만 맞는다
- 처리기는 예제 `pr-size`를 쓰고 `core` 큐로 간다. 선언형은 `domain-loadgen`, 에이전트는 `agent` 큐다
- 모델 제공자는 구현도 단가도 없는 `loadgen`이라 실제 모델을 부를 수 없다. 그래서 선언형 큐의 워커는 뜨지 않고 에이전트는 CLI를 띄우기 전에 거부된다. 두 종류의 워커 부하와 에이전트 메모리를 재려면 모델을 먼저 정해야 한다

-- 프로세스마다 자기 로그인 역할로 접속하고 코드가 실제로 쓰는 권한만 받는다. 표는 docs/design/db-roles.md.
-- 역할은 bot-deploy가 만든다. 없으면 이 파일이 실패해 권한 없이 배포되지 않는다.
-- bot_runtime에는 주지 않는다. 운영자 명령과 전용 워커의 역할은 아직 없어 여기에 적지 않는다.

-- 관문. inbox를 읽지 못한다. inbox_dedupe와 inbox_duplicate, gateway_receipt의 SELECT는 ON CONFLICT가 쓴다.
GRANT INSERT ON inbox TO bot_gateway;
GRANT SELECT, INSERT ON inbox_dedupe TO bot_gateway;
GRANT SELECT, INSERT, UPDATE (count) ON inbox_duplicate TO bot_gateway;
GRANT SELECT, INSERT, UPDATE (count) ON gateway_receipt TO bot_gateway;
GRANT EXECUTE ON FUNCTION inbox_add_partition(date), inbox_expired_partitions(), inbox_drop_partition(date),
    inbox_delete_expired_keys() TO bot_gateway;

-- 디스패처. 커서의 상한 트리거가 inbox의 SELECT를 쓴다. gateway_receipt는 reconcile-expect -check가 읽는다.
GRANT SELECT ON inbox, bot_block, gateway_receipt TO bot_dispatcher;
GRANT SELECT, UPDATE (last_id) ON inbox_cursor TO bot_dispatcher;

-- 워커. budget_run의 UPDATE (day)는 FOR UPDATE 잠금에만 필요하다. 차단은 걸기만 하고 풀지 못한다.
GRANT SELECT, INSERT, UPDATE (running, expires_at), DELETE ON slot TO bot_worker;
GRANT SELECT, INSERT, UPDATE (bot_id, runs, tokens, cost_nano) ON budget_day TO bot_worker;
GRANT SELECT, INSERT, UPDATE (day) ON budget_run TO bot_worker;
GRANT SELECT, INSERT, UPDATE (tokens, cost_nano, settled) ON budget_call TO bot_worker;
GRANT INSERT ON budget_notice TO bot_worker;
GRANT SELECT, INSERT ON bot_block TO bot_worker;
GRANT EXECUTE ON FUNCTION slot_renew(text, interval) TO bot_worker;

-- 게시기.
GRANT SELECT ON inbox, bot_block TO bot_publisher;
GRANT SELECT, INSERT, UPDATE (external_ref, sent_at), DELETE ON publication TO bot_publisher;

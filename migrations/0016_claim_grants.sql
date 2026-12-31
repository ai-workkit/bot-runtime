-- 디스패처가 128KiB를 넘는 이벤트 본문을 객체 저장소에 쓰기 전에 행을 넣고, 히스토리가 지워진 실행의 객체를 지운다.
-- 본문을 읽는 워커에는 주지 않는다. 객체의 위치와 해시는 작업에 들어 있다.
GRANT SELECT, INSERT (key, namespace, workflow_id), UPDATE (history_gone, check_at), DELETE ON claim_object TO bot_dispatcher;

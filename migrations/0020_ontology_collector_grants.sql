-- ontology 저장소의 수집기. inbox를 읽고 자기 커서만 옮긴다. 표는 docs/design/db-roles.md.
-- 역할은 bot-deploy가 먼저 만든다. 없으면 이 파일이 실패한다.
GRANT SELECT ON inbox, inbox_cursor TO bot_ontology_collector;
GRANT UPDATE (last_id) ON inbox_cursor TO bot_ontology_collector;

-- 열 권한은 행을 가리지 못한다. 수집기가 디스패처의 커서를 앞으로 옮기면 그사이의 이벤트가 처리되지 않는다.
-- 행 보안을 쓰면 디스패처에도 정책을 주어야 해서, 이 역할에만 걸리는 트리거로 막는다.
CREATE FUNCTION inbox_cursor_not_own() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    RAISE EXCEPTION '다른 소비자의 커서를 옮길 수 없음: % %', current_user, OLD.consumer
        USING ERRCODE = 'insufficient_privilege', CONSTRAINT = TG_NAME;
END
$$;
CREATE TRIGGER inbox_cursor_own BEFORE UPDATE ON inbox_cursor
    FOR EACH ROW WHEN (current_user = 'bot_ontology_collector' AND OLD.consumer <> 'ontology')
    EXECUTE FUNCTION inbox_cursor_not_own();

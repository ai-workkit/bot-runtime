-- 웹 페이지를 여는 전용 워커(화면 QA). 임대 갱신만 부르고 표의 권한은 받지 않는다. 표는 docs/design/db-roles.md.
-- 역할은 bot-deploy가 먼저 만든다. 없으면 이 파일이 실패한다.
GRANT EXECUTE ON FUNCTION slot_renew(text, interval) TO bot_external_worker;

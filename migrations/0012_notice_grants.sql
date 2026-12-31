-- 게시기가 예산 초과 알림을 읽고 보낸 시각을 남긴다. 알림을 넣거나 지우지 못한다.
-- UPDATE (sent_at)은 FOR UPDATE SKIP LOCKED에도 필요하다.
GRANT SELECT, UPDATE (sent_at) ON budget_notice TO bot_publisher;

-- 예산 API(cmd/budget-api). 워커와 같은 예산 표를 쓰고 자리(slot)는 쓰지 않는다. 표는 docs/design/db-roles.md.
-- 역할은 bot-deploy가 먼저 만든다. 없으면 이 파일이 실패한다.
GRANT SELECT, INSERT, UPDATE (bot_id, runs, tokens, cost_nano) ON budget_day TO bot_budget_api;
GRANT SELECT, INSERT, UPDATE (day) ON budget_run TO bot_budget_api;
GRANT SELECT, INSERT, UPDATE (tokens, cost_nano, settled) ON budget_call TO bot_budget_api;
GRANT INSERT ON budget_notice TO bot_budget_api;
GRANT SELECT, INSERT ON bot_block TO bot_budget_api;

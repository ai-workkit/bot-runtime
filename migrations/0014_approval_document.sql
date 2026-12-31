-- 게시기가 실행하는 액션의 승인 문서. 게시기가 제안 id를 넣으면 관문이 승인 게이트에서 읽어 채운다.
-- 관문은 문서를 넣기만 하고 표에서 다시 읽지 못한다. 문서는 게시기가 서명을 확인하기 전까지 믿지 않는 값이다.
CREATE TABLE approval_document (
    proposal_id  text        PRIMARY KEY CHECK (proposal_id ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'),
    requested_at timestamptz NOT NULL DEFAULT now(),
    answered_at  timestamptz,
    envelope     bytea       CHECK (octet_length(envelope) BETWEEN 1 AND 16384), -- bot-approval의 봉투 상한
    code         text        CHECK (code ~ '^[a-z][a-z0-9_]{0,63}$'), -- 문서가 나오지 않을 이유
    CHECK (num_nonnulls(envelope, code) = CASE WHEN answered_at IS NULL THEN 0 ELSE 1 END)
);

GRANT SELECT (proposal_id, requested_at, answered_at), UPDATE (answered_at, envelope, code) ON approval_document TO bot_gateway;
GRANT SELECT, INSERT (proposal_id), DELETE ON approval_document TO bot_publisher;

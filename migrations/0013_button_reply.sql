-- 승인 버튼을 누른 사람에게 보일 결과. 관문이 넣고 게시기가 response_url로 보내면서 지운다.
-- response_url은 토큰 없이 30분 동안 그 자리에 글을 올릴 수 있는 주소다. 게시기만 읽고, 지난 행은 게시기가 지운다.
CREATE TABLE button_reply (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    response_url text        NOT NULL CHECK (response_url ~ '^https://hooks\.slack\.com/actions/[A-Za-z0-9_/-]+$'),
    outcome      text        NOT NULL, -- 승인 게이트의 outcome. 200으로 답하지 않았으면 빈 글자
    code         text        NOT NULL,
    approvals    integer     NOT NULL,
    required     integer     NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now()
);

GRANT INSERT ON button_reply TO bot_gateway;
GRANT SELECT, DELETE ON button_reply TO bot_publisher;

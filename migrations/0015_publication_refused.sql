-- 올리지 않기로 확정한 승인된 게시의 이유. 온톨로지에 실패로 남기기 전에 넣는다.
-- 이 행이 있으면 거부한 까닭이 없어져도 올리지 않는다. 실패로 끝난 제안의 리뷰가 올라가는 것을 막는다.
ALTER TABLE publication
    ADD COLUMN refused text CHECK (refused ~ '^[a-z][a-z0-9_]{0,63}$'),
    ADD CHECK (refused IS NULL OR external_ref IS NULL);

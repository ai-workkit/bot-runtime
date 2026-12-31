-- 부르지 않은 방에 올린 글의 방과 날짜(UTC). 게시기가 방마다 모든 봇의 하루 글 수를 센다.
-- 보내지 않은 것이 확실한 글은 행이 지워져 수에서도 빠진다.
ALTER TABLE publication
    ADD COLUMN interject_room text CHECK (interject_room <> ''),
    ADD COLUMN interject_day  date,
    ADD CHECK ((interject_room IS NULL) = (interject_day IS NULL));
CREATE INDEX publication_interject ON publication (interject_room, interject_day) WHERE interject_room IS NOT NULL;

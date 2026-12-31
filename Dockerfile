# 실행 파일은 scripts/build-image.sh가 이미지 밖에서 만든다. 기반에는 시스템 인증서만 있고 셸이 없다.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG TARGETARCH
COPY bin/image/${TARGETARCH}/ /
# 정의와 워커를 같은 커밋으로 묶는다. 정의를 고치면 새 이미지를 배포한다
COPY bots /bots
# 배포 도구(bot-migrate)가 이 이미지 안에서 읽는다
COPY migrations /migrations
USER 65532:65532

#!/bin/sh
# 실행 파일을 만들어 이미지를 빌드한다.
# 사용: scripts/build-image.sh <아키텍처,...> <docker buildx build 인자>...
#   예: scripts/build-image.sh arm64 --load -t bot-runtime:dev
set -eu
cd "$(dirname "$0")/.."
archs=${1:?아키텍처가 필요함}
shift
commands="./cmd/gateway ./cmd/dispatcher ./cmd/worker ./cmd/publisher ./cmd/codec-server ./cmd/budget-api"
rm -rf bin/image
platforms=
for arch in $(echo "$archs" | tr , ' '); do
  mkdir -p "bin/image/$arch"
  # shellcheck disable=SC2086 # 명령마다 인자 하나
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w" -o "bin/image/$arch/" $commands
  platforms=$platforms${platforms:+,}linux/$arch
done
exec docker buildx build --platform "$platforms" --provenance=false "$@" .

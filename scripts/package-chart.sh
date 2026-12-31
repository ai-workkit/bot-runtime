#!/bin/sh
# 이미지 하나에 고정한 차트 묶음을 만든다. 저장소의 차트는 바꾸지 않는다.
# 사용: scripts/package-chart.sh git-<커밋 12자>@sha256:<다이제스트> <내보낼 폴더>
set -eu
cd "$(dirname "$0")/.."
tag=${1:?이미지 태그가 필요함} out=${2:?내보낼 폴더가 필요함}
echo "$tag" | grep -Eqx 'git-[0-9a-f]{12}@sha256:[0-9a-f]{64}' || { echo "git-<커밋 12자>@sha256:<다이제스트>가 아님: $tag" >&2; exit 1; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cp -R charts/bot-runtime "$work/"
TAG=$tag yq -i '.image.tag = strenv(TAG)' "$work/bot-runtime/values.yaml"
version=$(yq .version charts/bot-runtime/Chart.yaml)-${tag%%@*}
helm package "$work/bot-runtime" --version "$version" --app-version "${tag%%@*}" -d "$out"

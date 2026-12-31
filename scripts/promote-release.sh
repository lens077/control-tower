#!/usr/bin/env bash
# 把一个发布版本推进到 pre：改 values-pre.yaml 的三个镜像引用（tag@digest），重新渲染 deploy/pre，跑守门测试。
#
#   scripts/promote-release.sh 0.2.18
#
# 只改工作区、不碰 git：CI（ci.yml release job）在它之后提交并推送到 GitHub 与 GitLab；
# 本地也可以先跑一遍看 diff。版本必须是裸 semver X.Y.Z，与 ci.yml 触发 tag 的写法一致——
# 这个字符串会直接成为镜像 tag，image job 在同一次 workflow 里推过。
# 写入的 tag 值固定为 "X.Y.Z@sha256:<manifest digest>"，使任意节点首次拉取也走精确 digest
# （CCR 个人版后端 COS 的 http 重定向会被 containerd destination policy 拦住，见
#  kubernetes 仓 components/ccr-mirror/）。
set -euo pipefail

VERSION="${1:-}"
[[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "用法: $0 X.Y.Z（收到 '$VERSION'）" >&2; exit 64; }

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"
for tool in yq helm python3 go docker; do command -v "$tool" >/dev/null || { echo "缺少 $tool" >&2; exit 1; }; done

VALUES=deploy/chart/control-tower/values-pre.yaml
BASE=deploy/chart/control-tower/values.yaml
REGISTRY="$(yq -r '.registry' "$BASE")"

resolve_ref() {
  local repo="$1" ref digest
  ref="${REGISTRY}/${repo}:${VERSION}"
  digest="$(docker buildx imagetools inspect "$ref" --format '{{.Manifest.Digest}}' 2>/dev/null || true)"
  [[ "$digest" == sha256:* ]] || { echo "无法解析 ${ref} 的 digest（需能访问 ${REGISTRY}，CI 中应先 docker login）" >&2; exit 1; }
  printf '%s@%s' "$VERSION" "$digest"
}

CFG_REF="$(resolve_ref "$(yq -r '.config.image.repository' "$BASE")")"
WEB_REF="$(resolve_ref "$(yq -r '.configWeb.image.repository' "$BASE")")"
GW_REF="$(resolve_ref "$(yq -r '.gateway.image.repository' "$BASE")")"

before="$(yq '[.config.image.tag, .configWeb.image.tag, .gateway.image.tag] | join(" ")' "$VALUES")"
# yq -i 保留注释与流式列表写法；只改这三个键。
yq -i ".config.image.tag = \"$CFG_REF\" | .configWeb.image.tag = \"$WEB_REF\" | .gateway.image.tag = \"$GW_REF\"" "$VALUES"
after="$(yq '[.config.image.tag, .configWeb.image.tag, .gateway.image.tag] | join(" ")' "$VALUES")"
echo "→ pre 镜像 tag：$before → $after"

python3 scripts/deploy-render.py
# 渲染产物必须仍通过守门测试（TCR 前缀、tcr-pull、BFF 公网回调……），再做一次渲染一致性比对。
go test -count=1 ./deploy/
python3 scripts/deploy-render.py --check

echo "→ 改动文件："
git status --short -- "$VALUES" deploy/pre

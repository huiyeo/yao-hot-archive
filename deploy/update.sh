#!/usr/bin/env bash
# yao-hot 容器升级脚本：拉取镜像、重建容器、探测健康，失败时回退到上一个镜像。
# 镜像由 GitHub Actions 构建并推送到 GHCR，部署机不执行任何构建（ADR-0003、ADR-0008）。
#
# 用法：
#   sudo /opt/yao-hot/update.sh                  # 安装 latest
#   sudo VERSION=v1.0.1 /opt/yao-hot/update.sh   # 安装指定 tag

set -euo pipefail

IMAGE_REPO="${IMAGE_REPO:-ghcr.io/huiyeo/yao-hot}"
VERSION="${VERSION:-latest}"
PROJECT_DIR="${PROJECT_DIR:-/opt/yao-hot}"
STATE_FILE="${STATE_FILE:-/var/lib/yao-hot/deployed-image}"
HEALTH_URL="${HEALTH_URL:-http://127.0.0.1:8080/healthz}"
HEALTH_TRIES="${HEALTH_TRIES:-30}"

if [[ "${VERSION}" == "latest" ]]; then
  TARGET="${IMAGE_REPO}:latest"
elif [[ "${VERSION}" == */* || "${VERSION}" == *@* ]]; then
  # 已经是完整的镜像引用（repo:tag 或 repo@sha256:...）。
  TARGET="${VERSION}"
else
  TARGET="${IMAGE_REPO}:${VERSION}"
fi

compose() {
  docker compose --project-directory "${PROJECT_DIR}" -f "${PROJECT_DIR}/docker-compose.yml" "$@"
}

# 镜像引用写进 compose 项目的 .env，compose 插值从这里读取。
set_image() {
  printf 'YAO_HOT_IMAGE=%s\n' "$1" > "${PROJECT_DIR}/.env.new"
  mv -f "${PROJECT_DIR}/.env.new" "${PROJECT_DIR}/.env"
}

wait_healthy() {
  local i
  for i in $(seq 1 "${HEALTH_TRIES}"); do
    if curl -fsS "${HEALTH_URL}" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  return 1
}

# 把本地镜像解析成 repo@sha256:... 的不可变引用；解析不到时退回原始引用。
# 状态文件记 digest 而不是 tag，回退才可能退到与当前不同的构建（tag 会被重建）。
resolve_digest() {
  local ref="$1" digest
  digest="$(docker image inspect --format '{{if .RepoDigests}}{{index .RepoDigests 0}}{{end}}' "${ref}" 2>/dev/null || true)"
  if [[ -n "${digest}" ]]; then
    printf '%s\n' "${digest}"
  else
    printf '%s\n' "${ref}"
  fi
}

# 拉取并启动一个镜像引用，直到健康检查通过。任何一步失败都返回非零，交由调用方决定回退。
try_deploy() {
  local ref="$1"
  set_image "${ref}"
  if ! compose pull; then
    echo "ERROR: 拉取 ${ref} 失败。" >&2
    return 1
  fi
  if ! compose up -d; then
    echo "ERROR: 启动 ${ref} 失败。" >&2
    return 1
  fi
  if ! wait_healthy; then
    echo "ERROR: ${ref} 在 ${HEALTH_TRIES} 秒内未通过健康检查。" >&2
    compose logs --tail 80 >&2 || true
    return 1
  fi
  return 0
}

PREVIOUS="$(cat "${STATE_FILE}" 2>/dev/null || true)"

# 脚本被中断时提示可能停在半升级状态，避免操作者以为已经完成。
trap 'echo "WARN: 脚本被中断；/opt/yao-hot/.env 指向的镜像可能与正在运行的容器不一致，请重新执行 update.sh 核对。" >&2' INT TERM

echo "==> 部署 ${TARGET}"
if try_deploy "${TARGET}"; then
  NEW_STATE="$(resolve_digest "${TARGET}")"
  if printf '%s\n' "${NEW_STATE}" > "${STATE_FILE}" 2>/dev/null; then
    echo "OK: ${NEW_STATE} 健康检查通过。"
  else
    echo "WARN: 已部署 ${NEW_STATE}，但写入状态文件 ${STATE_FILE} 失败；下次回退仍会用旧记录 ${PREVIOUS:-<空>}。" >&2
  fi
  trap - INT TERM
  compose ps
  exit 0
fi

# 部署失败：能在回退范围内做的都做完，再退出。
if [[ -z "${PREVIOUS}" ]]; then
  echo "ERROR: 首次部署失败，没有可回退的上一个镜像。停止失败的容器。" >&2
  compose down || true
  exit 1
fi

if [[ "${PREVIOUS}" == "${TARGET}" ]]; then
  echo "ERROR: 状态文件记录的就是 ${TARGET}，没有不同的镜像可回退。停止失败的容器。" >&2
  compose down || true
  exit 1
fi

echo "==> 回退到 ${PREVIOUS}" >&2
if try_deploy "${PREVIOUS}"; then
  echo "ERROR: 已回退到 ${PREVIOUS}，升级失败。" >&2
  exit 1
fi

echo "ERROR: 回退到 ${PREVIOUS} 后仍未通过健康检查，服务可能处于停止状态，需人工处理。" >&2
exit 1

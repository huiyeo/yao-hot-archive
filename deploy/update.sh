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
else
  TARGET="${VERSION}"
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

PREVIOUS="$(cat "${STATE_FILE}" 2>/dev/null || true)"

echo "==> 拉取 ${TARGET}"
set_image "${TARGET}"
compose pull
compose up -d

if wait_healthy; then
  printf '%s\n' "${TARGET}" > "${STATE_FILE}"
  echo "OK: ${TARGET} 健康检查通过。"
  compose ps
  exit 0
fi

echo "ERROR: ${TARGET} 在 ${HEALTH_TRIES} 秒内未通过健康检查。" >&2
compose logs --tail 40 >&2 || true

if [[ -z "${PREVIOUS}" ]]; then
  echo "ERROR: 没有可回退的上一个镜像。" >&2
  exit 1
fi

echo "==> 回退到 ${PREVIOUS}" >&2
set_image "${PREVIOUS}"
compose up -d

if wait_healthy; then
  echo "ERROR: 已回退到 ${PREVIOUS}，升级失败。" >&2
  exit 1
fi

echo "ERROR: 回退到 ${PREVIOUS} 后仍未通过健康检查。" >&2
exit 1

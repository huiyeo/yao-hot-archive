#!/usr/bin/env bash
# Off-host binary pull & atomic upgrade script for yao-hot (ADR-0003).
# Never compiles on the deployment host; pulls prebuilt linux/amd64 artifact from GitHub Releases.
#
# Usage:
#   sudo ./deploy/update.sh                  # installs latest release
#   sudo VERSION=v1.0.0 ./deploy/update.sh   # installs specific release tag

set -euo pipefail

GITHUB_REPO="${GITHUB_REPO:-huiyeo/yao-hot}"
VERSION="${VERSION:-latest}"
INSTALL_PATH="${INSTALL_PATH:-/opt/yao-hot/bin/yao-hot}"
SERVICE_NAME="${SERVICE_NAME:-yao-hot}"
HEALTH_URL="${HEALTH_URL:-http://127.0.0.1:8080/healthz}"

if [[ "$(uname -s)" != "Linux" || "$(uname -m)" != "x86_64" ]]; then
  echo "ERROR: yao-hot release binary targets Linux x86_64 (detected $(uname -s)/$(uname -m))." >&2
  exit 1
fi

if [[ "${VERSION}" == "latest" ]]; then
  BASE_URL="https://github.com/${GITHUB_REPO}/releases/latest/download"
else
  BASE_URL="https://github.com/${GITHUB_REPO}/releases/download/${VERSION}"
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

BIN_NAME="yao-hot-linux-amd64"
SUM_NAME="yao-hot-linux-amd64.sha256"

echo "==> Downloading ${BIN_NAME} (${VERSION}) from ${BASE_URL}..."
curl -fsSL "${BASE_URL}/${BIN_NAME}" -o "${TMP_DIR}/${BIN_NAME}"
curl -fsSL "${BASE_URL}/${SUM_NAME}" -o "${TMP_DIR}/${SUM_NAME}"

echo "==> Verifying SHA-256 checksum..."
(cd "${TMP_DIR}" && sha256sum -c "${SUM_NAME}")

chmod 0755 "${TMP_DIR}/${BIN_NAME}"
mkdir -p "$(dirname "${INSTALL_PATH}")"

echo "==> Installing atomically to ${INSTALL_PATH}..."
mv -f "${TMP_DIR}/${BIN_NAME}" "${INSTALL_PATH}.new"
mv -f "${INSTALL_PATH}.new" "${INSTALL_PATH}"

echo "==> Restarting systemd service ${SERVICE_NAME}..."
systemctl restart "${SERVICE_NAME}"

echo "==> Verifying service health at ${HEALTH_URL}..."
for i in $(seq 1 15); do
  if curl -fsS "${HEALTH_URL}" >/dev/null 2>&1; then
    echo "OK: ${SERVICE_NAME} is healthy."
    systemctl status "${SERVICE_NAME}" --no-pager -l | head -n 15
    exit 0
  fi
  sleep 1
done

echo "ERROR: ${SERVICE_NAME} did not become healthy at ${HEALTH_URL} within 15s." >&2
journalctl -u "${SERVICE_NAME}" -n 40 --no-pager >&2 || true
exit 1

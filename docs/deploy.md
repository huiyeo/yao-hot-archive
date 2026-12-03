# yao-hot 部署与运维手册（`hot.524070.xyz`）

本手册面向单台 2 核 / 2.4GB 内存 / 29GB 磁盘的 Ubuntu x86_64 服务器。

遵循 **ADR-0003**：部署机不执行 `go build`，也不执行 `docker build`；镜像由 GitHub Actions 构建并推送到 GHCR，部署机只负责拉取镜像与运行容器。运行方式见 **ADR-0008**，备份见 **ADR-0006**。

---

## 1. 宿主机准备

### 1.1 安装 Docker（官方 apt 仓库）

```bash
sudo install -m 0755 -d /etc/apt/keyrings
sudo curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
sudo chmod a+r /etc/apt/keyrings/docker.asc
echo \
  "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu \
  $(. /etc/os-release && echo "${UBUNTU_CODENAME:-$VERSION_CODENAME}") stable" \
  | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
sudo apt-get update
sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin
sudo systemctl enable --now docker
```

`unattended-upgrades` 会自动跟进同一仓库的安全更新。

### 1.2 目录与权限

容器以 uid 65532（distroless 的 `nonroot`）运行，数据目录必须属于这个 uid。

```bash
sudo mkdir -p /opt/yao-hot /var/lib/yao-hot /etc/yao-hot /var/log/caddy
sudo chown -R 65532:65532 /var/lib/yao-hot
sudo chmod 0750 /var/lib/yao-hot /etc/yao-hot
```

### 1.3 环境变量文件

```bash
sudo cp deploy/yao-hot.env.example /etc/yao-hot/yao-hot.env
sudo chown root:root /etc/yao-hot/yao-hot.env
sudo chmod 0640 /etc/yao-hot/yao-hot.env
sudo nano /etc/yao-hot/yao-hot.env
```

必填项：

- `YAO_HOT_ADMIN_PASSWORD`：站主登录密码
- `YAO_HOT_SESSION_SECRET`：使用 `openssl rand -hex 32` 生成
- `YAO_HOT_PUBLIC_BASE_URL=https://hot.524070.xyz`
- `YAO_HOT_COOKIE_SECURE=true`
- Cloudflare R2 备份凭据（`YAO_HOT_R2_*`）

`YAO_HOT_ADDR` 保持 `0.0.0.0:8080`：容器内监听全部地址，compose 只把端口发布到宿主机 `127.0.0.1:8080`，公网流量一律经过 Caddy。

### 1.4 放置 compose 文件与升级脚本

```bash
sudo cp deploy/docker-compose.yml /opt/yao-hot/docker-compose.yml
sudo cp deploy/update.sh /opt/yao-hot/update.sh
sudo chmod 0755 /opt/yao-hot/update.sh
```

### 1.5 Caddy 反向代理

将 `deploy/Caddyfile` 中的 `hot.524070.xyz` 站点配置加入 `/etc/caddy/Caddyfile`，校验并重载：

```bash
sudo caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

Caddy 留在宿主机，反代到 `127.0.0.1:8080`，并用 `health_uri /healthz` 每 30 秒探测一次。

## 2. 首次部署

```bash
sudo /opt/yao-hot/update.sh
```

脚本把要使用的镜像写进 `/opt/yao-hot/.env`，拉取镜像、重建容器，并在 30 秒内轮询 `http://127.0.0.1:8080/healthz`。拉取、启动或探测任一步失败都会走同一套回退：首次运行没有可回退的镜像时，脚本会停掉失败的容器再退出，不会把未通过探测的容器留在后台重试。

容器内只有 `/yao-hot` 一个可执行文件，根文件系统只读，唯一的可写路径是挂载进容器的 `/var/lib/yao-hot`。

## 3. 首次启动初始化核对

1. 全新空库首次启动时，程序会自动幂等导入 4 个默认关注领域及种子信源：
   - **AI**（`ai`，逐条评分，门槛 60 / 65 / 76，默认私密）
   - **财经**（`finance`，逐条评分，门槛 60 / 65 / 76，默认私密）
   - **国际新闻**（`world`，热度驱动，48h ≥ 3 独立信源，门槛 55 / 60 / 68，默认私密）
   - **中国新闻**（`china`，热度驱动，48h ≥ 3 独立信源，门槛 55 / 60 / 68，覆盖官方口径 + 海外视角，默认私密）
2. 访问 `https://hot.524070.xyz/admin/login`，用站主密码登录。
3. 在后台「模型与预算」中配置：
   - **DeepSeek**（`https://api.deepseek.com/v1`，模型 `deepseek-chat`）：用于预筛、评分、写作、事件归组、成员复核、按需翻译。
   - **硅基流动 SiliconFlow**（`https://api.siliconflow.cn/v1`，免费模型 `BAAI/bge-m3`，单价填 `0`）：用于向量嵌入。
   - 核对月度预算上限（默认 `$20`）。
4. 在后台「信源管理」中逐一点击「试抓」验证各初始种子信源的连通性与解析结果，按需启停或增删。
5. 确认内容质量满意后，再在「关注领域」中将希望对外公开的领域可见性从「私密」切换为「公开」。

> 注意：后续重启服务绝不会覆盖站主对关注领域或信源的任何修改，也不会重新导入已删除的默认领域。

## 4. 日常升级与回滚

1. 推送版本 tag（例如 `git tag v1.0.1 && git push origin v1.0.1`）。
2. 等待 GitHub Actions 的 `CI & Off-Host Release` 工作流通过全量测试，并把 `ghcr.io/huiyeo/yao-hot:v1.0.1` 与 `:latest` 推送到 GHCR。
3. 在部署机执行：

```bash
sudo VERSION=v1.0.1 /opt/yao-hot/update.sh
```

回滚就是把版本换回上一个 tag：

```bash
sudo VERSION=v1.0.0 /opt/yao-hot/update.sh
```

当前正在运行的镜像记录在两处：`/opt/yao-hot/.env` 里的 `YAO_HOT_IMAGE`，以及 `/var/lib/yao-hot/deployed-image`。后者记录的是 `repo@sha256:...` 形式的镜像 digest，而不是 tag，因为 `:latest` 之类的 tag 会被重新构建覆盖，记 tag 无法把钱退到与当前不同的构建。脚本在拉取、启动或健康探测任一步失败时都会按记录回退，回退前先拉取该镜像，回退完成后同样探测健康并打印结果。

## 5. Cloudflare R2 备份恢复演练（ADR-0006）

每日凌晨 03:00（Asia/Shanghai）`yao-hot` 通过 SQLite `VACUUM INTO` 生成一致性在线快照，gzip 压缩后上传至 R2（默认路径 `<prefix>/yao-hot-YYYYMMDD-HHMMSS.db.gz`，保留 30 天）。快照的临时文件写在 `TMPDIR`（指向数据卷）里，不占用容器内存。

建议上线前与每季度执行一次恢复演练（可在临时目录验证，不影响线上库）：

### 5.1 下载最近快照并校验完整性

```bash
mkdir -p /tmp/yao-hot-restore
aws s3 ls "s3://${YAO_HOT_R2_BUCKET}/yao-hot/" \
  --endpoint-url "${YAO_HOT_R2_ENDPOINT}"

aws s3 cp "s3://${YAO_HOT_R2_BUCKET}/yao-hot/yao-hot-20261203-030000.db.gz" \
  /tmp/yao-hot-restore/backup.db.gz \
  --endpoint-url "${YAO_HOT_R2_ENDPOINT}"

gunzip -c /tmp/yao-hot-restore/backup.db.gz > /tmp/yao-hot-restore/yao-hot.db
sqlite3 /tmp/yao-hot-restore/yao-hot.db "PRAGMA integrity_check;"
# 期望输出: ok
```

### 5.2 正式回滚恢复到生产路径

```bash
# 1. 停止容器，避免写入冲突
cd /opt/yao-hot && sudo docker compose stop

# 2. 留存当前损坏/旧库副本以便排查
sudo mv /var/lib/yao-hot/yao-hot.db /var/lib/yao-hot/yao-hot.db.before-restore.$(date +%s) || true
sudo rm -f /var/lib/yao-hot/yao-hot.db-wal /var/lib/yao-hot/yao-hot.db-shm

# 3. 放入恢复后的数据库并修正属主（容器以 uid 65532 写入）
sudo cp /tmp/yao-hot-restore/yao-hot.db /var/lib/yao-hot/yao-hot.db
sudo chown 65532:65532 /var/lib/yao-hot/yao-hot.db
sudo chmod 0640 /var/lib/yao-hot/yao-hot.db

# 4. 启动容器并验证健康检查与数据
cd /opt/yao-hot && sudo docker compose up -d
curl -fsS http://127.0.0.1:8080/healthz
sudo docker compose ps

# 5. 清理临时目录
rm -rf /tmp/yao-hot-restore
```

## 6. 巡检

```bash
# 内存与 CPU（对照 ADR-0003：常驻 <= 400MB，峰值 <= 700MB）
sudo docker stats --no-stream yao-hot

# 容器日志（json-file 驱动，单文件 10MB，保留 3 个）
sudo docker logs --tail 100 yao-hot

# 容器状态与重启原因
cd /opt/yao-hot && sudo docker compose ps
sudo docker inspect --format '{{.State.Status}} {{.RestartCount}}' yao-hot
```

`mem_reservation: 400m` 与 `mem_limit: 700m` 在 compose 文件里，改预算时改那两行再 `docker compose up -d`。`GOMEMLIMIT=350MiB` 保留在同一份文件的 `environment` 里。

宿主机自身的守护进程占用（`dockerd`、`containerd`）不在 yao-hot 的 700MB 预算内，用下面的命令单独看：

```bash
ps -o rss= -C dockerd,containerd | awk '{s+=$1} END {print s/1024 " MB"}'
```

## 7. 端口约定与新增服务

Caddy 只反代到宿主机 `127.0.0.1`。yao-hot 占用 `8080`，后续服务从 `8081` 开始往上分配，每个服务在自己的仓库里带一份 compose 文件、发布到自己那段端口，再在 `/etc/caddy` 里加一段站点配置并 `systemctl reload caddy`。

新增服务不改动 `/opt/yao-hot` 下的任何文件。

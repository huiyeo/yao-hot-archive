# yao-hot 部署与运维手册（`hot.524070.xyz`）

本手册面向单台 2 核 / 2.5GB 内存 / 25GB 磁盘、已安装 Caddy 与 `systemd` 的 Linux x86_64 服务器。
遵循 **ADR-0003**：**严禁在部署机本地执行 `go build`**，所有二进制均由 GitHub Actions 异地编译产出，部署机只负责拉取静态单文件产物并运行。

---

## 1. 首次部署准备

### 1.1 创建专用系统用户与目录

```bash
sudo useradd --system --home-dir /var/lib/yao-hot --shell /usr/sbin/nologin yao-hot || true
sudo mkdir -p /opt/yao-hot/bin /var/lib/yao-hot /etc/yao-hot /var/log/caddy
sudo chown -R yao-hot:yao-hot /var/lib/yao-hot
sudo chmod 0750 /var/lib/yao-hot /etc/yao-hot
```

### 1.2 配置环境变量

复制模板并填入真实密钥：

```bash
sudo cp deploy/yao-hot.env.example /etc/yao-hot/yao-hot.env
sudo chown root:yao-hot /etc/yao-hot/yao-hot.env
sudo chmod 0640 /etc/yao-hot/yao-hot.env
sudo nano /etc/yao-hot/yao-hot.env
```

必填项：
- `YAO_HOT_ADMIN_PASSWORD`：站主登录密码
- `YAO_HOT_SESSION_SECRET`：使用 `openssl rand -hex 32` 生成
- `YAO_HOT_PUBLIC_BASE_URL=https://hot.524070.xyz`
- `YAO_HOT_COOKIE_SECURE=true`
- Cloudflare R2 备份凭据（`YAO_HOT_R2_*`）

### 1.3 安装 `systemd` 服务

```bash
sudo cp deploy/yao-hot.service /etc/systemd/system/yao-hot.service
sudo systemctl daemon-reload
sudo systemctl enable yao-hot
```

服务已内置 ADR-0003 内存硬预算与优雅停机：
- `GOMEMLIMIT=350MiB`
- `MemoryHigh=400M`（常驻软限额）
- `MemoryMax=700M`（峰值硬限额）
- `KillSignal=SIGTERM` + `TimeoutStopSec=15s`

### 1.4 拉取静态二进制并启动

发布一个 Git tag（如 `v1.0.0`）触发 `.github/workflows/release.yml` 自动测试并构建 `yao-hot-linux-amd64` 与 SHA-256 校验文件，然后在部署机拉取：

```bash
sudo ./deploy/update.sh
# 或指定版本：
# sudo VERSION=v1.0.0 ./deploy/update.sh
```

### 1.5 配置 Caddy 反向代理

将 `deploy/Caddyfile` 中的 `hot.524070.xyz` 站点配置加入 `/etc/caddy/Caddyfile`，校验并重载：

```bash
sudo caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

---

## 2. 首次启动初始化核对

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

---

## 3. 日常版本升级（异地构建）

1. 在本地或 GitHub 推送新版本 tag（例如 `git tag v1.0.1 && git push origin v1.0.1`）。
2. 等待 GitHub Actions `CI & Off-Host Release` 工作流通过全量测试并发布 Release。
3. 在部署机执行：
   ```bash
   sudo ./deploy/update.sh
   ```
   脚本会自动下载产物、校验 SHA-256、原子替换 `/opt/yao-hot/bin/yao-hot`、重启 `yao-hot` 并探测 `http://127.0.0.1:8080/healthz`。

---

## 4. Cloudflare R2 备份恢复演练（ADR-0006）

每日凌晨 `yao-hot` 会通过 SQLite `VACUUM INTO` 生成一致性在线快照，gzip 压缩后上传至 R2（默认路径 `<prefix>/yao-hot-YYYYMMDD-HHMMSS.db.gz`，保留 30 天）。

建议上线前与每季度执行一次恢复演练（可在临时目录验证，不影响线上库）：

### 4.1 下载最近快照并校验完整性

```bash
# 使用 rclone 或 aws cli（配置好 R2 endpoint）列出并下载最新快照
mkdir -p /tmp/yao-hot-restore
aws s3 ls "s3://${YAO_HOT_R2_BUCKET}/yao-hot/" \
  --endpoint-url "${YAO_HOT_R2_ENDPOINT}"

aws s3 cp "s3://${YAO_HOT_R2_BUCKET}/yao-hot/yao-hot-20261203-030000.db.gz" \
  /tmp/yao-hot-restore/backup.db.gz \
  --endpoint-url "${YAO_HOT_R2_ENDPOINT}"

# 解压并做 SQLite 完整性检查
gunzip -c /tmp/yao-hot-restore/backup.db.gz > /tmp/yao-hot-restore/yao-hot.db
sqlite3 /tmp/yao-hot-restore/yao-hot.db "PRAGMA integrity_check;"
# 期望输出: ok
```

### 4.2 正式回滚恢复到生产路径

```bash
# 1. 停止服务，避免写入冲突
sudo systemctl stop yao-hot

# 2. 留存当前损坏/旧库副本以便排查
sudo mv /var/lib/yao-hot/yao-hot.db /var/lib/yao-hot/yao-hot.db.before-restore.$(date +%s) || true
sudo rm -f /var/lib/yao-hot/yao-hot.db-wal /var/lib/yao-hot/yao-hot.db-shm

# 3. 放入恢复后的数据库并修正权限
sudo cp /tmp/yao-hot-restore/yao-hot.db /var/lib/yao-hot/yao-hot.db
sudo chown yao-hot:yao-hot /var/lib/yao-hot/yao-hot.db
sudo chmod 0640 /var/lib/yao-hot/yao-hot.db

# 4. 启动服务并验证健康检查与数据
sudo systemctl start yao-hot
curl -fsS http://127.0.0.1:8080/healthz
systemctl status yao-hot --no-pager

# 5. 清理临时目录
rm -rf /tmp/yao-hot-restore
```

---

## 5. 内存与运行状态巡检

```bash
# 查看 systemd 实时内存与峰值（对照 ADR-0003: 常驻 <= 400M，峰值 <= 700M）
systemctl show yao-hot -p MemoryCurrent -p MemoryPeak

# 查看服务日志
journalctl -u yao-hot -n 100 --no-pager
```

# 用 Docker Compose 管理宿主机上的应用服务

部署机将来还要跑别的服务，所以应用统一交给 Docker Compose 托管：镜像由 GitHub Actions 构建并推送到 `ghcr.io/huiyeo/yao-hot`，部署机只负责拉取镜像与重建容器。Caddy 继续留在宿主机，把 `hot.524070.xyz` 反向代理到 `127.0.0.1:8080`；应用容器只把端口发布到 `127.0.0.1`，后续服务各自带一份 compose 文件并占据 `80xx` 段里尚未使用的一个端口。SQLite 单文件通过 bind mount 放在 `/var/lib/yao-hot`，容器以非 root 的 uid 65532 运行，根文件系统只读。ADR-0003 的 400MB 与 700MB 预算原样保留，只是施加位置从 systemd 的 `MemoryHigh`、`MemoryMax` 换成 compose 的 `mem_reservation`、`mem_limit`；`dockerd` 自身的占用另行计入宿主机。镜像仍然只在 CI 中构建，部署机不执行 `go build`，也不执行 `docker build`。

## Considered Options

- **保留 systemd 加静态二进制**：回滚要重新下载历史 release，升级逻辑是一份需要自己维护的脚本，将来每新增一个服务都要再写一套同样的东西。
- **把 Caddy 一并搬进 compose**：入口层与应用层的生命周期不同，Caddy 一年可能都不到一次变更，而它已经在宿主机上稳定运行并持有证书。
- **宿主机上一个总 compose 文件管所有服务**：升级一个服务需要改动所有服务的定义，冲突面比收益大。

## Consequences

部署机需要安装 Docker 与 compose 插件，多出 `dockerd` 的常驻内存与一层新的排查界面，`fail2ban`、`auditd` 这类宿主机工具看不到容器内部。备份仍由进程内的 `VACUUM INTO` 加 R2 上传完成（ADR-0006），临时文件目录通过 `TMPDIR` 指到数据卷上。

# 单个 Go 进程加 SQLite，服务端直接输出 HTML

**Status**: 部署方式部分由 [ADR-0008](0008-containerize-app-services.md) 取代，单进程、SQLite 存储、服务端输出 HTML 这三条决定保持有效。


为了守住 ADR-0003 的内存预算，整个服务只有一个 Go 进程：采集、调度、模型处理、网页和后台全部在这个进程里，数据存在 SQLite 单文件中，页面由服务端直接拼成 HTML 输出，只配少量 JavaScript。我们没有沿用 AIHOT 那套 Node.js、PostgreSQL、React 服务端渲染的多进程组合，因为单单 PostgreSQL 就要占 150–300MB，Node 每个进程也要 150MB 以上。本平台是一人写入、多人只读，SQLite 的单写者模型足够应付。全文搜索用 SQLite 自带的 FTS5。向量照 AIHOT 的做法存成数组，只在最近 14 天的事件里暴力比对。部署时由站主机器上已有的 Caddy 反向代理到 hot.524070.xyz。

## Consequences

AIHOT 的 TypeScript 代码不能直接复用，只能把思路翻译成 Go。如果以后要支持多人同时写入，就得迁移到 PostgreSQL。

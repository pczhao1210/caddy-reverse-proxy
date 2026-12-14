# 架构

[English](ARCHITECTURE.md)

## 目标形态

```text
Internet
  -> VM 静态公网 IP
  -> platform gateway container :80/:443
    -> embedded Caddy runtime
    -> route table
    -> 显式私网上游或同机 Docker 容器

Operators
  -> management UI/API :8080 or management host route
```

该平台被有意打包为单一网关镜像。控制平面拥有路由与证书策略状态并渲染 Caddy JSON 配置。Caddy 内置 Azure DNS provider，负责 HTTP、HTTPS、HTTP-01/DNS-01 证书管理、WebSocket 升级和反向代理行为。

## 运行时组件

- Gateway 进程：启动 API 服务、协调循环和 Caddy 运行时。
- Caddy 运行时：必需子进程，监听默认 80/443 入口及已配置的 Listener 端口，通过本地管理端点接收配置：默认是平台状态目录下权限为 `0600` 的 Unix socket，并关闭 Caddy 配置 autosave。启动失败或运行中异常退出会终止容器，由编排器重启。
- 路由来源：持久化 Listener、Backend Pool 和 Routing Rule，以及同机部署时可选的 Docker 发现。
- Reconciler：串行执行渲染、Caddy 加载及应用版本确认。启动和后台使用 applied 资源，手动 Apply 捕获 desired 资源。API 在获取变更锁前读取请求体，持锁后重新鉴权，本地提交后即释放。健康探测与单独串行的 Azure 操作在两把锁外执行，以取消和代次校验保护状态发布。
- 请求安全基线：在每条代理规则前生成 Caddy 原生匹配器和处理器，执行请求体上限、方法/路径拒绝以及直连客户端 IP/CIDR 策略。
- 设置存储：原子持久化 Console 管理的安全、认证、期望 Deployment 和 Azure 设置。安全、令牌和证书策略更新使用已应用路由，确认 Caddy 加载后再落盘并公开 API 状态，失败时补偿回滚运行配置；Deployment 和 Azure 客户端改动在重启后生效。
- Health checker：最多 8 个并发请求，每轮 10 秒预算，保留路由顺序并记录就绪状态。
- Audit logger：将路由、bind、协调、DNS 和 NSG 变更摘要追加写入 JSONL 状态文件。
- 管理 UI：静态资源被内嵌进 Go 二进制并由 API 进程提供服务。
- 运行时探针：`/livez` 表示控制面存活；`/readyz` 和兼容端点 `/healthz` 要求 Caddy 已就绪。

## VM 流程

```text
Listener + Backend Pool + Routing Rule -> 路由编译器 -> 运行时路由模型 -> Caddy 配置
旧 Route API / Docker bind ----------------^              ^
本机 Docker Engine -> 可选自动发现 ------------------------+
```

独立网关 VM 默认关闭 Docker 发现，Console/API 路由指向 VNet 私网 IP 或 DNS。与工作负载同机时，可以通过受限 socket proxy 读取 Docker 标签。工作负载不应直接暴露宿主机端口，而应与网关容器共享私有 Docker 网络。

## 状态与持久化

平台将版本化路由资源、审计数据、Console 证书策略和 Console 管理的设置保存在 `/data/platform`。`settings.json` 包含管理员令牌；它与其他敏感状态在 POSIX 文件系统上的创建权限为 `0600`。旧路由文件会被原子迁移为 Listener、Backend Pool 和 Routing Rule。Caddy 证书存储位于 `/data/caddy`。生产环境必须持久化整个 `/data`。Azure VM 部署 bind mount `/var/lib/caddy-reverse-proxy`；已有主机上的 `start.sh` 使用 `~/docker_files/caddy-reverse-proxy`。

v3 路由封装一次原子保存 desired/applied 快照及版本，对外资源/ZIP 格式仍为 v2。旧 v1/v2 文件迁移为已应用基线；普通待应用编辑重启后不会自动激活。ZIP 导入先暂存在内存，Caddy 接受后逐文件落盘；返回错误会触发补偿，但不保证跨文件崩溃原子性。

封装另保留上一成功路由快照。预览与确认使用同一管理写锁，绑定确切的显式路由快照和导入标识。回滚走正常的加载与提交路径，不直接替换文件；线上重试不会发布 desired。仪表盘读取运行确认和库存采样，不因此触发发现、签发或访问云端。

空路径与 `/` 使用统一的空根前缀。同一 Listener 上的等价根规则会被拒绝，包括旧文件中的重复项；有歧义的文件保持原样，交由操作人员纠正。

Azure 资源归属由本地稳定 `azure-instance-id` 标识，不进入配置 ZIP。DNS 写删校验归属并使用 ETag；NSG 名称按实例隔离，旧资源或其他实例资源不自动接管。HTTP/HTTPS 端点渲染为独立 Caddy server。内部管理代理保留 API 凭据至回环地址，业务 protected 代理仍移除凭据；管理静态资源公开，设置管理域名时必须启用 API 鉴权。

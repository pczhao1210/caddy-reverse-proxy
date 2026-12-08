# 安全

[English](SECURITY.md)

## 公网边缘模型

平台容器是一个公网边缘网关。默认情况下，只有 80 和 443 端口应该对互联网开放。只有路由确有需要时才开放自定义 Listener 端口，并尽可能限制其 NSG 来源前缀。管理端口 8080 应保持私有，只绑定到本地回环，通过 VPN 保护，或者仅通过专用且带认证的管理域名暴露。

## 管理 API

轻量管理 API 使用管理员令牌或令牌 allowlist。SSH 隧道保护传输，但不能替代 API 认证。隧道两端均绑定回环地址，限制 SSH 来源，保留 Caddy Admin Unix socket，并隔离不受信任的 Docker 网络对端。不要给业务用户发放管理员令牌。`GATEWAY_ADMIN_TOKEN` 或 `GATEWAY_ADMIN_TOKENS` 应使用高强度随机值（32–512 个 `A-Z a-z 0-9 . _ ~ -` 字符）。系统拒绝不合规令牌，令牌比较为常量时间，Caddy 访问日志删除网关令牌 Header。

Console 的**设置**页面可以轮换管理员令牌；只有 Caddy 接受配置且设置落盘后，新令牌才立即生效并使旧令牌失效。未提交的更新返回 HTTP 503 并保留旧管理凭据；运行配置恢复失败会明确报错，需要运维介入。Console 管理的设置保存在 `/data/platform/settings.json`，权限为 `0600`；该文件以认证所需形式包含令牌。持久化磁盘、备份和整个 `/data` 都必须作为含敏感信息的状态保护。

受保护路由在代理请求前会删除所有已启用的网关凭据 Header。如果上游需要自己的 `Authorization`，应关闭 bearer 网关认证并改用专用网关 Header。

Console 的**安全**页面控制请求体上限、拒绝方法/路径、直连客户端 CIDR 策略、内部路由范围，以及受保护路由接受哪些令牌 Header。必须至少保留一种受保护路由令牌策略。`remote_ip` 表示直接连接 Caddy 的对端；除非另行设计可信代理链，否则不要把转发 Header 当作可信客户端身份。

## Docker Socket

不要将 `/var/run/docker.sock` 直接暴露给不受信任的容器或网络。`vm` 配置档可以使用 `make compose-up-proxy` 通过 Docker socket proxy 进行发现，并限制为必要的检查权限。

## Caddy 管理端点

默认情况下，Caddy 管理端点是 `<GATEWAY_STATE_DIR>/caddy-admin.sock` Unix socket，权限为 `0600`，同一网络命名空间内的其他进程（包括独立 Azure 部署使用的 host network）无法通过 TCP 访问。由于控制平面自行持久化期望状态，Caddy 配置 autosave 已关闭。显式设置 `GATEWAY_CADDY_ADMIN_ENDPOINT=http://127.0.0.1:2019` 会恢复回环 TCP 监听；该端点绝不能对公网可达。

## Azure 身份

控制面 Azure 操作与 Azure DNS-01 都应优先使用 VM 的系统分配托管身份。独立 VM 脚本会创建该身份，但角色授权仍需手工完成：托管 Zone 授予 `DNS Zone Contributor`，启用 NSG 协调时在目标 NSG 授予 `Network Contributor`。没有托管身份的环境可为 DNS-01 使用 App Registration；客户端密钥只保存在 `/data/platform/certificate.json` 中，API 永不回传。该文件在 POSIX 文件系统上以 `0600` 创建。绝不能把客户端密钥、服务主体密码或本地 Azure 令牌写入镜像。

## 网络规则

VM NSG 应允许公网 TCP 80/443，以及明确需要公开的自定义 Listener 端口；TCP 22 应限制在运维来源 CIDR 或私有管理路径。8080 只绑定 VM 回环地址，不能创建入站规则。后端端口应只允许网关 VM 私网 IP 或所在子网；部署脚本不会修改后端 NSG 或主机防火墙。

## 依赖适用性证据

自定义 Caddy 构建包含可审计的 Smallstep JOSE v4 迁移补丁和架构独立的导入/二进制证据。OpenPGP 适用性声明只能通过校验哈希的扫描包装脚本使用，不能作为全局忽略。发布要求两个架构候选和补丁上游基础版本 SBOM 都通过扫描。原始告警会保留；适用告警为零不代表永久安全证明。补丁来源、兼容性变化及移除条件见[运维指南](docs/operations.zh-CN.md#本地-jose-迁移与证据绑定扫描)。

# AI Docker Farm 边缘网关

[English](README.md)

AI Docker Farm 边缘网关是一个面向 Docker 与 Azure 工作负载的自托管入口平台。它被设计为单个容器镜像，可直接在 80 和 443 端口接收互联网流量，通过内嵌的 Caddy 运行时转发请求，提供管理 UI，并协调 Docker 发现以及 Azure DNS 与网络状态。

已发布镜像：`docker.io/pczhao1210/caddy-reverse-proxy:latest`  
2026-12-03 的 digest：`sha256:47e06850ff871b9af80cb6e031c9073c3f1535808e651097b01387a80858d892`（多平台索引，基于 [2026-10-30 基线](docs/operations.zh-CN.md#依赖升级与配置修复2026-10-30)构建：Caddy v2.11.7、Alpine 3.24.3）。固定 digest 前请用 `docker buildx imagetools inspect` 重新解析。

[2026-12-03 安全加固与依赖刷新](docs/operations.zh-CN.md#安全加固与依赖刷新2026-12-03)仅为源码/本地构建变更，尚未发布。其中包含不兼容变更（管理员令牌策略、Caddy Admin API 改用 Unix socket、暴露模式失败即关闭），升级前请阅读迁移说明。构建包含[可审计的本地 JOSE v4 补丁与证据绑定扫描](docs/operations.zh-CN.md#本地-jose-迁移与证据绑定扫描)，发布要求安装 Trivy。socket-proxy Compose 部署需要按该说明预先准备受控配套镜像。

## MVP 范围

- 单一网关容器镜像。
- 通过权限为 `0600` 的本地 Unix socket 管理端点管理内嵌 Caddy 运行时。
- 使用 Go 构建控制平面 API，并内嵌静态管理 UI。
- VM 部署支持显式路由，并可在与 Docker 工作负载同机时启用标签发现。
- 可从 Cloud Shell 或本地 Azure CLI 环境交互创建独立 Azure VM。
- 支持 HTTP-01 与 Azure DNS-01 自动 HTTPS，包括通配符证书。
- Azure DNS-01 支持托管身份与 App Registration 两种认证方式。
- 内置请求体上限、危险方法/路径拒绝和 IP/CIDR 访问策略等请求安全基线。
- Console 可管理安全策略、登录令牌轮换、期望 Deployment 及 Azure DNS/NSG 设置。
- 支持安全的配置 ZIP 导入/导出，导入后先审阅再应用，且不包含证书或秘密材料。

## 部署方式

### 同机 VM

网关与工作负载运行在同一台 Ubuntu VM 上。它加入服务所在的 Docker 网络，通过受限 Docker socket 或 socket 代理发现容器，并将公网流量转发到内部容器名和端口。

### 独立 Azure VM

网关运行在独立 Ubuntu VM 上，使用一个 Standard 静态公网 IP。它通过 VNet 私网地址或私有 DNS 访问后端，并使用显式路由；不需要 Load Balancer 或 NAT Gateway。

## Quick Start

在仓库根目录直接启动 VM 配置档：

```sh
./start.sh start
```

脚本会在每次启动前拉取 `pczhao1210/caddy-reverse-proxy:latest`，并且只启动一个网关容器。80/443 对外发布，Console 仅绑定 `127.0.0.1:8080`，全部状态持久化到 `~/docker_files/caddy-reverse-proxy`。如果 `.env` 没有自定义管理员令牌，脚本会自动生成，在启动时显示一次，并随数据目录持久化。启动网关需要本机 Docker；本机尚未安装 Docker 时，改用下方交互部署脚本的同机模式。

打开 `http://127.0.0.1:8080` 并登录。仪表盘分别显示已保存的路由修订、Caddy 确认的修订以及最近采样的异常。路由编辑先保存为草稿；查看差异后再确认发布或丢弃。没有草稿时，可以预览并恢复上一个成功的**路由**版本。重试线上配置不会发布草稿。详见[路由与管理操作](docs/operations.zh-CN.md#路由-ui-字段语义)。

安全策略与令牌变更立即生效，不夹带路由草稿。Deployment 和 Azure 集成影响启动期客户端及拓扑，仍须重启并由启动器提供相应的 Docker 网络、Socket 和端口映射。申请 `*.example.com` 时，打开**证书**，同时添加 `*.example.com` 与 `example.com`，选择 Azure DNS 并填写认证设置。通配符不覆盖根域名。

**设置 > 配置文件**迁移路由、设置和签发策略，不迁移私钥、证书、管理令牌、Azure 客户端密钥、日志或运行数据。不安全的上游 Header 值会阻止迁移，不会被静默删除。导入只暂存到内存；取消会恢复导入前的本地草稿。确认后才应用审阅过的配置；证书异步签发，启动期设置仍须重启。

需要通过容器名访问已有工作负载时，将网关加入对应 Docker network：

```sh
DOCKER_NETWORKS=frontend,internal ./start.sh start
```

其他生命周期命令支持 `build` 与 `--build` 两种形式：

```sh
./start.sh build
./start.sh push
./start.sh stop
./start.sh restore
```

`build` 和 `push` 在 [GitHub Actions](.github/workflows/gateway-image.yml) 上运行。默认命令成功只表示**已派发**，不表示**已完成**。用 `./start.sh build --follow` 或 `./start.sh push -f`（也可写 `follow`）可看到本次运行的链接，在终端追踪各任务进度，失败时返回非零退出码。按 Ctrl+C 只停止查看，不会取消云端任务。

运行失败时，跟踪模式会显示失败步骤的链接及各架构可用的检查结果。之后可用 `./start.sh ci-logs RUN_ID` 重新查看摘要，不会触发构建或发布镜像。

请在干净且已推送的分支上运行；本机只需 Git 和已登录的 GitHub CLI（`gh`），不需要 Docker、Buildx 或 ARM 模拟器。`build` 分别在原生 AMD64、ARM64 运行器上扫描并启动镜像，提供三天内可下载的产物，不发布。`push` 从默认分支独立执行同样的检查，两个架构都通过后才更新 Docker Hub 的多架构 `latest`。首次配置 Docker Hub 凭据及下载镜像见[多架构发布](docs/operations.zh-CN.md#多架构发布)。需要本机单架构镜像时仍可用 `make docker-build`。

如需发布其他仓库，可覆盖 `IMAGE` 或 `PUSH_IMAGE`；`start.sh` 会把传入的任何 tag 或 digest 都替换为 `latest`。`stop` 保留数据目录。`restore` 只删除受管容器、选定镜像及 `~/docker_files` 下经过路径保护的项目目录，不会修改 `.env` 或 Git 文件。端口、镜像仓库、network 与路径覆盖方式见 `./start.sh help`。

交互部署脚本支持两种模式：创建独立 Azure VM，或只在当前机器部署网关容器。Azure 模式需要 Azure Cloud Shell，或本地 Bash 4+ 与 Azure CLI；同机模式需要 Bash 4+，并会检测 Docker。Docker 未安装时，脚本可在 Debian/Ubuntu 上经确认安装；服务未启动或当前用户无标准 socket 权限时，也会在说明变更并征得确认后尝试修复。任选下面一段执行；两种方式都会先下载到临时文件，仅在下载成功后运行：

```bash
deploy_script=$(mktemp) && curl -fsSL -o "$deploy_script" https://raw.githubusercontent.com/pczhao1210/caddy-reverse-proxy/main/deploy/vm/deploy.sh &&
	bash "$deploy_script"
status=$?
rm -f "${deploy_script:-}"
test "$status" -eq 0
```

```bash
deploy_script=$(mktemp) && wget -qO "$deploy_script" https://raw.githubusercontent.com/pczhao1210/caddy-reverse-proxy/main/deploy/vm/deploy.sh &&
	bash "$deploy_script"
status=$?
rm -f "${deploy_script:-}"
test "$status" -eq 0
```

选择第一种模式会创建 Azure 基础设施：交互选择订阅、区域、VNet、子网、VM 规格和系统盘，创建静态公网 IP、NSG、NIC、托管身份及 Ubuntu VM，安装 Docker 并启动网关。在当前机器部署时选择第二种模式；脚本会复用仓库中的 `start.sh`，或把最小 launcher 文件安装到 `~/caddy-reverse-proxy`，只启动容器，不修改 Azure 基础设施或 DNS。

已克隆仓库时可分别运行 `make azure-vm-deploy` 或 `make container-deploy`。部署镜像默认为 `pczhao1210/caddy-reverse-proxy:latest`，可通过 `IMAGE` 覆盖；Azure 模式支持 `ROLLBACK_ON_ERROR=false`，同机模式支持与 `start.sh` 相同的 `CONTAINER_NAME`、`DATA_DIR`、端口和 `DOCKER_NETWORKS` 覆盖。权限、持久化与网络约束见 [docs/deployment.zh-CN.md](docs/deployment.zh-CN.md)。

## 仓库结构

```text
backend/             Go 控制平面、Caddy 集成、内嵌 UI
config/              平台与路由配置示例
deploy/vm/           独立 Azure VM 脚本与 Docker Compose 部署
docs/                运维与安全文档
```

## 当前实现状态

当前实现包括管理 API、内嵌 Alpine.js UI、可选 Docker 标签发现、显式与通配符路由、Caddy 配置渲染、`protected/internal/public` 暴露模式、轻量请求安全基线、Caddy 生命周期监督、存活/就绪端点、路由与证书原子持久化、Azure DNS-01 通配符证书、路由健康检查、审计日志、多 Azure DNS Zone 协调，以及交互式独立 Azure VM 部署。

生产部署见 [docs/deployment.zh-CN.md](docs/deployment.zh-CN.md)，运行参数见 [docs/operations.zh-CN.md](docs/operations.zh-CN.md)，剩余能力缺口见 [docs/roadmap.zh-CN.md](docs/roadmap.zh-CN.md)。

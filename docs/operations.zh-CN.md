# 运维指南

[English](operations.md)

本文合并本地启动、独立/同机 VM 部署说明、Docker 发现标签和运行时配置，减少分散重复的文档。

## 环境文件

`.env.example` 是示例文件。`start.sh` 不强制要求本地 `.env`；只有需要部署专用环境变量覆盖时才创建：

```sh
cp .env.example .env
```

`.env` 已被 Git 忽略，可保存部署专用值。令牌为空或仍是 `change-me` 时，`start.sh` 会在持久化目录生成强随机令牌并覆盖示例值。所有管理员令牌必须为 32–512 个字符，且只能包含 `A-Z a-z 0-9 . _ ~ -`；`start.sh`、`make compose-prod-up` 和控制平面都会在启动前拒绝其他值。`start.sh` 按变量名把令牌传给 Docker，令牌不会出现在宿主机进程列表中，并且只在新生成令牌时打印。`/config/platform.example.json` 和 `/data/platform/routes.json` 等路径都是容器内部路径。

布尔值将 `1`、`true`、`yes`、`y`、`on` 视为真。其他非空值都视为假。

## 本地快速运行

```sh
./start.sh start
```

该命令只启动一个容器，发布 80/443，将管理 UI 绑定到 `127.0.0.1:8080`，并把 `~/docker_files/caddy-reverse-proxy` bind mount 到 `/data`。使用脚本显示的令牌登录。`stop` 保留该目录；`restore` 经过 `~/docker_files` 路径保护后删除它。

在默认 bridge 网络下，Docker 发现会优先使用 inspect 得到的容器 IP 作为上游地址。这样网关可以代理同一 bridge 网络内的容器，而不依赖 Docker DNS 名称。

## Docker 网络可达性

Caddy 只能代理网关容器在网络层可以访问到的上游。如果网关只加入一个新的自定义 Docker network，而工作负载容器仍然只在 Docker 默认 `bridge` 网络里，那么通常无法通过容器 DNS 名称访问这些容器；直接访问容器 IP 也可能被 Docker 的 bridge 隔离规则阻断。

可选模式如下：

- 本地预览时让网关和工作负载保持在同一个网络，例如默认 bridge。
- 将需要被路由的工作负载额外加入网关的自定义 network。
- 当需要路由多个隔离网络中的工作负载时，让网关同时加入多个 Docker network。
- 将工作负载发布到宿主机端口，然后显式路由到宿主机可达地址，例如已配置时的 `http://host.docker.internal:<port>`，或典型 Linux Docker bridge 下的 `http://172.17.0.1:<port>`。
- 当明确需要代理宿主机本地服务时，有意识地使用 host 网络模式。

推荐的 VM 实践：网关以普通容器运行，只把网关的端口发布到宿主机，并让网关加入它需要服务的工作负载网络。工作负载端口保持在 Docker 网络内部私有。这样既保留容器网络隔离，又能让 Caddy 路由多个应用网络。

不要把 `network_mode: host` 当成“让网关加入多个 Docker network”的方式。Host 网络模式会让容器进入宿主机网络命名空间，Docker 不会把这种模式和普通的多 network attach 混用。只有当上游是宿主机本地服务，或部署明确需要宿主机网络命名空间行为时，才使用 host 模式。

### 混合网络示例

假设 Portainer 运行在宿主机网络，网关运行在 `proxy-net`，其他程序仍在默认 `bridge` 网络。网关必须同时具备到这三类上游的可达路径：

- Portainer：如果 Portainer 监听宿主机端口 `9443`，网关路由写成 `https://host.docker.internal:9443`。Linux 上需要给网关容器加 `--add-host=host.docker.internal:host-gateway`；不使用该名称时，也可以写典型 bridge 网关地址 `https://172.17.0.1:9443`。
- `proxy-net` 内的服务：让服务和网关都加入 `proxy-net`，上游可写成 `http://service-name:port`。
- 默认 `bridge` 内的服务：推荐把该服务额外加入 `proxy-net`，然后也用 `http://service-name:port`。如果不能改网络，只能使用 Docker inspect 得到的 bridge IP，例如 `http://172.17.0.5:8080`，或把服务发布到宿主机端口后从网关访问宿主机地址。

示例命令：

```sh
docker network create proxy-net

docker run -d --name gateway \
	--network proxy-net \
	--add-host=host.docker.internal:host-gateway \
	-p 80:80 -p 443:443 -p 127.0.0.1:8080:8080 \
	-v "$HOME/docker_files/caddy-reverse-proxy:/data" \
	-v /var/run/docker.sock:/var/run/docker.sock:ro \
	--env-file .env \
	pczhao1210/caddy-reverse-proxy:latest

docker network connect proxy-net app-on-bridge
```

对应显式路由示例：

```json
{
	"routes": [
		{
			"host": "portainer.example.com",
			"exposure": "protected",
			"enabled": true,
			"https": true,
			"source": "explicit",
			"upstreams": [{ "name": "portainer", "url": "https://host.docker.internal:9443" }]
		},
		{
			"host": "app.example.com",
			"exposure": "public",
			"enabled": true,
			"https": true,
			"source": "explicit",
			"upstreams": [{ "name": "app", "url": "http://app-on-bridge:8080" }]
		}
	]
}
```

这个场景里，关键不是网关是否在 `host` 模式，而是每个 upstream 地址从网关容器内部是否能访问。建议优先把要代理的容器加入 `proxy-net`，把 host 上的服务通过 `host.docker.internal` 或宿主机 bridge 网关地址显式暴露给网关。

## Host 网络模式

Host 网络模式可以代理上游，但权衡不同：

- 网关可以不通过 `-p` 直接绑定宿主机 80/443。
- 可以通过 `127.0.0.1:<port>` 访问宿主机本地服务。
- Docker 自动发现仍然需要挂载 Docker socket 或使用 socket proxy。
- 发现到的容器 IP 通常仍可代理，但 host 网络会取消网关容器自身的网络隔离。
- 普通 Docker Engine 下主要适用于 Linux，不建议作为默认预览路径。

如需代理宿主机本地上游，建议创建显式路由，例如 `http://127.0.0.1:3000`。

## Make 目标

| Target | Purpose |
|---|---|
| `make check` | 本机 Go vet/race、Console 与脚本测试、Shell 语法和两套示例 Compose 配置检查。需要模块指定的 Go 工具链、CGO、Node、jq、Bash 和 Docker Compose CLI，不启动容器栈。 |
| `make test` | 在 Go 工具链容器中运行测试。 |
| `make docker-build` | 构建 `IMAGE`，默认 `pczhao1210/caddy-reverse-proxy:latest`。 |
| `make docker-build-companions` | 在本地构建受控 socket-proxy 与示例 httpbin 镜像，不发布镜像。 |
| `make docker-push` | 为 `IMAGE` 构建、验证并发布 AMD64 + ARM64。 |
| `make docker-run` | 使用 `ENV_FILE` 在 Docker bridge 网络上本地运行镜像，默认 `.env`。管理端和 HTTP 只发布到 `127.0.0.1:8080` 与 `127.0.0.1:8081`。 |
| `make compose-up` | 启动 VM 示例栈。 |
| `make compose-up-proxy` | 通过 Docker socket proxy 启动 VM 示例栈。 |
| `make compose-prod-up` | 启动生产 VM 栈并等待就绪。 |
| `make compose-prod-down` | 停止生产 VM 栈并保留数据卷。 |
| `make azure-vm-deploy` | 交互创建并启动独立 Azure VM 网关。 |
| `make test-e2e` | 构建一次性 Compose 项目，使用随机回环端口、临时状态，不挂 Docker socket。检查确认前不能命中、确认后能收到后端专属标记。请在获准的测试机上运行。 |
| `make compose-down` | 停止 VM 示例栈。 |
| `make compose-down-proxy` | 停止独立的 socket-proxy 示例栈。 |

两套示例通过 [docker-compose.base.yml](../deploy/vm/docker-compose.base.yml) 共享管理域名、证书域名和 DNS challenge 等设置。请使用各自的 Make 入口，不要直接运行基础文件。只有直连示例为网关挂载 Docker socket。除非同步调整端口映射与健康探针，否则容器内监听请保持 80/443/8080；`GATEWAY_MANAGEMENT_PORT` 仅修改宿主机回环端口。

默认构建与推送目标为已发布的 Docker Hub 仓库：

```sh
make docker-build
make docker-push
```

发布到其他仓库或不可变 tag 时覆盖 `IMAGE`。

## 多架构发布

镜像工作流并行运行 Go 和脚本检查（`make -j2 --output-sync=target check`），两者都通过后才会启动两个原生构建任务。原生镜像构建使用新编译的定制 Caddy 二进制运行真实 Caddy 测试；交叉构建会跳过异架构目标的该运行步骤。本机检查和镜像冒烟测试都不能替代隔离路由 E2E。

**失败诊断：** 工作流摘要显示各架构最后执行的阶段、检查耗时和退出码。`policy-blocked`（Trivy 退出码 42）表示候选未通过强制策略，`tool-error` 表示检查命令执行异常，两者都阻止发布。原始扫描完成不代表可以发布。原生构建与验证步骤失败时，`gateway-diagnostics-<模式>-<架构>-<尝试次数>` 单独保留摘要三天，不混入已验证镜像或晋升凭据。公开摘要不包含原始报告、容器日志或凭据。

**单架构机器推荐方式：** `./start.sh build` 和 `./start.sh push` 默认触发 [Gateway image 工作流](../.github/workflows/gateway-image.yml) 后立即返回，不使用本机 Docker、仓库凭据或模拟器。工作流须已进入默认分支。本机通过 `gh auth login` 登录具有 Actions 写权限的 GitHub 账号，先提交并推送源码分支。启动脚本核对远端分支与本地 `HEAD`，工作流再次校验预期 SHA。派发成功不表示构建或发布成功。

**在终端查看进度：** 两个命令后均可加 `--follow`、`-f` 或 `follow`，例如 `./start.sh build --follow`、`./start.sh push -f`。脚本打印运行链接，只追踪 GitHub 为本次派发返回的 ID，即使同一提交上有并发任务也不会跟错。工作流失败或无法继续追踪时返回非零退出码。按 Ctrl+C 只断开本地查看；用终端中打印的 `gh run watch RUN_ID --exit-status` 可重新连接，无须再次触发构建或发布。

跟踪的工作流失败时，终端会列出失败任务、步骤链接和可用的 Trivy 阶段标记（UTC 时间、结果、退出码和耗时）。即使读不到日志，也会保留跟踪命令的退出码。`./start.sh ci-logs RUN_ID` 使用 `gh` 和 `awk` 按数字 ID 读取已有运行，不需要干净的工作树或 Docker。该只读命令的退出码表示能否读取运行摘要，不代表构建成功。旧运行没有阶段标记时，可查看步骤链接。新的检查失败也会在 Actions 中标注阶段和失败类型。

- **Build：** 分别在原生 `ubuntu-24.04`（AMD64）、`ubuntu-24.04-arm`（ARM64）构建镜像，执行绑定证据的 Trivy 扫描与运行冒烟检查。不向镜像仓库写入，不使用 Docker Hub 密钥。验证后的两个 Docker 镜像各保留为三天的 Actions 产物。用 `gh run list --workflow gateway-image.yml` 找到运行，`gh run watch RUN_ID --exit-status` 查看结果；例如用 `gh run download RUN_ID -n gateway-build-arm64 -D image-arm64` 下载，再用 `docker load -i image-arm64/image-arm64.tar` 导入。只有导入或运行下载的镜像才需要本机 Docker。
- **Push：** 在 GitHub **Settings → Environments** 创建 `dockerhub-release`，部署来源**仅允许默认分支**，不要放行标签或功能分支。添加环境密钥 `DOCKERHUB_USERNAME` 和 `DOCKERHUB_TOKEN`（对目标 Docker Hub 仓库有读写权限，无须删除权限）。不要把这些值放入仓库级 secrets、`image-build` 环境、`.env` 或工作流输入。`./start.sh push` 不要求先 `build`。两个原生运行器分别按摘要推送、拉取准确的运行镜像、扫描并启动，记录验证过的摘要。最终任务合并两个索引，逐一核对其子摘要和验证记录，再次检查旧目标后才按摘要晋升并复核 `latest`。晋升前失败不会改变 `latest`，不会部署网关或沿用上一次本地失败的候选。
- 仓库必须启用 Actions 并能使用这两种运行器。如果某一架构不可用或失败，不要跳过检查。Actions 会串行执行本仓库的发布任务；还须避免其他发布器同时改同一标签。`PUSH_IMAGE` 使用 Docker Hub `namespace/repository`，`start.sh` 会将标签统一为 `latest`。

**本地替代方式：** `make docker-build` 仅构建本机架构。`make docker-push` 仍供已配置好的开发机在本地发布双架构镜像，保留显式的 `IMAGE=repository:tag`。两条发布路径共享[验证和晋升逻辑](../scripts/publish-multiarch.sh)。不要对单架构镜像执行普通 `docker push ...:latest`。

**本地 Trivy 日志：** `make docker-build` 不运行 Trivy。本地验证镜像时，[scan-image.sh](../scripts/scan-image.sh) 在 `TMPDIR`（默认 `/tmp`）下创建私有目录 `gateway-trivy.*`，按阶段记录标准错误输出和检查结果，每个阶段结束后回显到终端。验证成功只删除本次镜像的日志；失败时终端会打印保留目录、镜像 ID 和架构。请在本机查看 `.log` 文件，排查后删除该目录；系统清理临时文件时也可能删除它。这些日志不是 JSON 报告，不一定包含策略拒绝的具体原因。显式指定的报告输出和 Actions 诊断行为不变。

发布机需要 Docker、Buildx、`jq`、`sha256sum`、Trivy（已验证 0.76.1）和支持 `--retry-all-errors` 的 `curl`。请在终端直接使用 `docker login` 登录。builder 与本机 Docker daemon 都需要能够执行两种目标架构，以便进行运行时检查。以下一次性配置适用于 Linux AMD64 开发机；binfmt 命令具有特权，会更改宿主机级执行支持，必须获得宿主机所有者许可，不应在网关 VM 上执行：

```sh
docker run --privileged --rm tonistiigi/binfmt@sha256:400a4873b838d1b89194d982c45e5fb3cda4593fbfd7e08a02e76b03b21166f0 --install arm64
docker buildx create --name gateway-multiarch --driver docker-container \
	--driver-opt image=moby/buildkit@sha256:6c2fa84a6b61ccd72899dde4239f8d5717f05f9a8ca6f3cad185fb1a95a94de3
docker buildx inspect gateway-multiarch --bootstrap
make docker-push
```

已有合适的 builder 时可通过 `MULTIARCH_BUILDER` 复用；脚本不会改变默认 builder，也不会自动安装模拟器。ARM 发布机则需要相应的 AMD64 执行支持。Go 与 xcaddy 在 `BUILDPLATFORM` 原生编译，明确指定目标 OS/架构；目标 Alpine 阶段仍执行 Caddy 版本/插件检查。Ubuntu 宿主机不需要 Ubuntu 容器基底。已配置的 builder 和缓存会保留，供后续发布复用。

即使宿主机 Docker daemon 无法运行 ARM64，BuildKit 自带的模拟能力仍可能完成 ARM64 镜像构建。因此，异构容器退出并报 `exec format error`，不代表 ELF 头架构错误。发布脚本现在分别报告容器状态/启动日志与真正的 ELF machine 不匹配；只扫描不启动的容器也会显式选择镜像平台。获批的 binfmt 命令注册的是当前宿主机内核，宿主机重启后可能需要重新注册。不要为绕过启动失败而静默执行特权配置或重建 builder。

2026-10-30 追加执行验证时，已先取得宿主机所有者明确授权，仅注册 ARM64 binfmt。两个实际不可变候选均通过启动、ELF、Caddy/Azure 插件、就绪/存活及匿名/认证 API 检查，没有晋升 registry 目标标签。全部后端普通 Go 测试以 ARM64 可执行文件在 QEMU 下运行，使用候选镜像的真实 ARM64 Caddy，只读挂载测试/源码，无外部网络、云端集成或 Docker socket，覆盖路由、TLS、HTTP/3、内部 CA 与证书；AMD64 通过原生 race/vet。两个候选的原始/SBOM/适用性扫描也通过，44 项扫描/发布回归通过，覆盖启动即退出及 ELF 检查前退出的竞争。未运行 ARM64 race、原生 ARM 硬件/性能或真实云端/ACME 验证。下方此前“ARM64 无法执行”的记录属于注册前基线。

本地发布先推送唯一的 `multiarch-*` 候选标签，Actions 则在两个原生任务通过后创建该标签。两种路径都验证不可变清单、各平台镜像配置、绑定证据的漏洞门槛、ELF 架构、Caddy 版本及 Azure DNS 插件。隔离容器须通过就绪、存活、匿名 401 和带令牌的 API 检查。证据缺失/被篡改或仍有漏洞都会阻止晋升。状态为临时数据，仅映射随机回环管理端口，不挂载真实 Docker socket，也不开启云端集成。检查失败不会更新目标标签；临时容器会清理，已创建的候选标签保留供排查。

更新目标标签前会确认它的摘要未在构建期间改变。这是乐观检查，不是 registry 原子比较交换；同一标签的发布仍需串行执行。更新时使用已验证的索引摘要，并在更新后再次核对；更新后的验证报错需要先检查仓库，不应盲目重试。保留输出中的旧摘要用于回退。经授权，可用 `docker buildx imagetools create --prefer-index=false --tag <repository:tag> <repository>@<previous-digest>` 恢复旧引用；恢复旧单架构 manifest 也会移除 ARM64 支持。

可用 `docker buildx imagetools inspect pczhao1210/caddy-reverse-proxy:latest` 检查平台列表。AMD64 和 ARM64 用户都执行普通 `docker pull pczhao1210/caddy-reverse-proxy:latest`，由 Docker 自动选择。Buildx provenance 可能显示为 `unknown/unknown`，它们是证明元数据，不是额外可运行架构。发布不会重启已部署的容器。

2026-09-22 发布索引为 `sha256:21edcc864fa5405df5ceecab2e0368220fa9a8ad2de51d5833020b9941eec852`，运行层压缩体积约 AMD64 29.1 MiB、ARM64 27.3 MiB。旧 AMD64 单架构 manifest 为 `sha256:d493c1622f67c5b905ef9abc212bb7b6ac5b0de4a146925f78ad92400555a255`。

验证证据：`node --test scripts/publish-multiarch.test.cjs` 的 15 项隔离发布测试通过，覆盖失败路径和标签处理；原生全量 Go race/vet 与真实 Caddy 测试通过。交叉编译的 Caddy/证书测试包在 QEMU 的无网络 ARM64 容器中通过，包含 HTTP/TLS/Host/鉴权和存储锁检查；两个已发布架构均通过最终镜像冒烟测试。未验证原生 ARM 硬件性能、真实云端/ACME 或生产负载。下方安全例外仍未关闭。当时发布脚本不运行漏洞扫描器；现在会运行[本地 JOSE 迁移与证据绑定扫描](#本地-jose-迁移与证据绑定扫描)中的 Trivy 门禁，存在发现项时阻止提升标签。

## 安全加固与依赖刷新（2026-12-03）

下表包含 2026-12-14 的网关工具链与依赖更新。控制平面、定制 Caddy 和 `make test` 共用按摘要固定的 Go 1.27.5 构建镜像。构建日志会显示两个二进制实际使用的 Go 版本。单独构建的示例 httpbin 保持不变。请独立核实已发布镜像的摘要，不要从源码基线推断发布状态。

| 组件 | 选定版本 |
|---|---|
| 网关与定制 Caddy 的 Go 工具链 | 1.27.5 |
| Caddy / xcaddy / Azure DNS 插件 | 2.11.9 / 0.4.7 / 0.7.0 |
| CertMagic（控制平面与 Caddy） | 0.25.6 |
| Azure azcore / azidentity | 1.24.0 / 1.15.0 |
| Azure DNS / Network SDK | 1.2.0 / 12.2.0（Network API 为 `2026-05-01`） |
| `x/crypto` / `x/net` / `x/text`（两套依赖图） | 0.60.0 / 0.64.0 / 0.44.0 |
| Caddy CEL / Chi / go-jose v4 | `cel.dev/cel-go` 0.33.4 / 5.5.0 / 4.1.9 |
| Caddy QUIC / compress / Prometheus common | 0.64.1（0.65 起移除了 Caddy 2.11.9 使用的 HTTP/3 qlog API；控制平面 HTTP/3 测试客户端使用 0.66.0）/ 1.20.5 / 0.74.0 |
| Smallstep crypto / certificates | 0.91.1 / 0.30.2，附带本地 JOSE v4 迁移，现使用 go-jose 4.1.9 |
| 网关运行时 Alpine Linux / UI Alpine.js | 3.24.4 / 3.17.6（[第三方声明](../backend/internal/ui/static/vendor/NOTICE.md)） |
| 重建的 socket proxy / 示例 httpbin | 基于 HAProxy 3.4.9 的 0.5.0 / 使用 Go 1.27.4 构建的 2.26.0 |

go-jose 4.1.7 修复了五个安全公告（GHSA-r39w-98wm-9pp6、GHSA-27pc-rm86-68pq、GHSA-p9j4-2j95-j4rv、GHSA-v6h2-qj3f-2h6v、GHSA-c67m-wr4h-2ccg）；Caddy 依赖图、Smallstep 补丁和 security-evidence 门禁现在都要求 4.1.9。截至 2026-12-03，这些是 go-jose 仓库级安全公告，OSV、govulncheck 和 Trivy 尚未对 4.1.6 报告，因此仅靠扫描结果为零并不会发现旧版本问题。go-jose 4.1.7 对无法解析或为 `null` 的 protected header 统一返回 `invalid protected header` 错误；本地 Smallstep 补丁据此更新了唯一一个断言旧 JSON 错误文本的 OIDC 畸形令牌测试，该令牌仍会被拒绝。caddy-dns/azure 0.7.0 需要比原替换版本更新的 `x/crypto`、`x/net` 和 `x/text`，因此提高了这些替换版本，避免悄悄降级插件声明的依赖。同时刷新了 `x509roots/fallback`、RPC genproto 和 Google API 快照；SCEP 保留已审阅的提交固定。

2026-12-14 的依赖追加修复将两套依赖图中的 `golang.org/x/net` 升至 v0.64.0，因为本地镜像扫描在 v0.63.0 上报告了 CVE-2026-97044 和 CVE-2026-97047。同时将它要求的 `x/crypto` v0.60.0 固定到两套依赖图，避免 xcaddy 的替换项将其降级。需要重建两个二进制并重新执行证据绑定门禁；仅更新 Go 工具链不会更新这些模块。发布策略仍包含 UNKNOWN 严重级别。

本次追加修复的验证：模块校验、Go vet 和启用重建定制 Caddy 的全量 race 测试通过。本地原生 AMD64 构建、运行冒烟检查和证据绑定的 Trivy 0.76.1 门禁通过；使用 2026-12-14 的扫描数据库，原始、上游依赖和过滤后三份报告均为零告警，并核对了最终两个二进制实际生效的模块版本。未验证 ARM64、云端工作流、真实云服务/ACME 或部署，没有发布镜像。

Alpine 3.24.4 已是最新补丁版本，但按 digest 固定的镜像早于已修复的 busybox、OpenSSL（`libssl3`/`libcrypto3` 3.5.10）和 zlib 软件包。因此网关、socket-proxy 与 httpbin 的运行阶段都会在固定基础镜像上执行 `apk upgrade --no-cache`，使用的仓库与原有 `apk add` 相同。重新构建时镜像内的软件包版本可能变化，应重新构建并扫描，而不是假定两次构建逐字节一致。

### 不兼容变更与迁移

- **管理员令牌策略与恢复。** 令牌必须为 32–512 个 `A-Z a-z 0-9 . _ ~ -` 字符。只要 `/data/platform/settings.json` 存在，即使缺少令牌字段也会覆盖环境变量。停止网关，私下备份状态，用可信本地编辑器替换该文件中的 `auth.adminToken`。检查 `auth.adminTokens`，保留 `auth.required`、原属主及 `0600` 权限，再重启验证新令牌可用、已退役令牌被拒绝。不要将凭据放入命令行参数、日志或聊天。只删除字段**不会**重新启用环境令牌。
- **Caddy Admin API 改用 Unix socket。** `GATEWAY_CADDY_ADMIN_ENDPOINT` 为空时，Caddy Admin API 监听 `unix://<GATEWAY_STATE_DIR>/caddy-admin.sock`（权限 `0600`），不再监听 TCP `127.0.0.1:2019`，同一网络命名空间或 host network VM 上的其他进程无法访问。由于控制平面自行持久化期望状态，Caddy 配置 autosave 已关闭。socket 绝对路径不得超过 100 字节。现有 `.env` 若显式设置 `http://127.0.0.1:2019`，仍使用回环 TCP 监听。
- **暴露模式失败即关闭。** 只接受 `public`、`protected`、`internal`（空值视为 `public`）。路由 API、路由规则、Docker 绑定和持久化路由文件都会拒绝其他值，而不是把它当作 public。包含未知值的持久化文件现在会加载失败；请在备份副本中修正后再恢复。`exposure.mode` 未知或 `caddy.host` 无效的 Docker 标签会被跳过，并在该容器的路由警告中说明原因。
- **管理域名优先。** 管理路由在用户路由之前渲染，同一域名的用户路由会被忽略，因此用户路由无法遮蔽或截获管理流量。
- **Compose 项目名。** 示例、socket-proxy 示例和生产 Compose 文件现在声明不同的项目名（`caddy-reverse-proxy-sample`、`caddy-reverse-proxy-socket-proxy-sample` 和 `vm`）。此前示例与生产共用项目名 `vm`，示例执行 `down --volumes` 可能删除生产资源。生产保留 `vm` 以便原地升级。socket-proxy 示例中的代理只在内部 `gateway-control` 网络可达。
- **环境变量整数范围。** `GATEWAY_AZURE_NSG_PRIORITY` 必须为 100–4096，`GATEWAY_HEALTH_TIMEOUT_SECONDS` 为 1–300，`GATEWAY_RECONCILE_SECONDS` 为 1–86400；超出范围时启动失败，而不是继续使用。

### 其他加固

- Caddy 访问日志在写入日志环和 stderr 前删除 `X-Admin-Token` 与已配置的自定义网关 Header；Caddy 本身继续脱敏 `Authorization` 和 `Cookie` 的值。网关令牌比较使用常量时间。
- 管理端 JSON 请求体限制为 1 MiB（HTTP 413）；配置归档仍为 8 MiB。管理服务器设置了读取、空闲和请求头大小限制。未认证的变更请求在等待配置锁之前即被拒绝。
- 管理端响应设置 `X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer` 和 `frame-ancestors 'none'` 内容安全策略；`/api/*` 响应为 `Cache-Control: no-store`。由于 Alpine.js 需要 `unsafe-eval`，未设置脚本 CSP。
- Azure NSG 协调按语义比较规则（前缀和端口不区分顺序，忽略空列表和只读字段），未变化的规则不再在每次协调时重写。
- 手动绑定 Docker 容器时需提供完整容器 ID 或名称，或至少 12 个字符且无歧义的 ID 前缀。生成的资源 ID 在进程内唯一。持久化 JSON 文件在原子重命名后还会同步目录。
- `deploy.sh` 会报告 Azure CLI 列表失败，而不是显示空选项；`cloud-init status` 退出码 2（可恢复错误）按警告处理。`start.sh` 会校验 `WAIT_TIMEOUT`，并按 digest 固定清理用的回退镜像。

## 依赖升级与配置修复（2026-10-30）

这是[2026-12-03 刷新](#安全加固与依赖刷新2026-12-03)之前的源码/本地构建基线，而不是已发布版本。没有修改 `latest` 或运行中的部署。下方九月的结果仅是历史记录，不能作为本次变更的验证。

| 组件 | 选定版本 |
|---|---|
| 两个 Go 构建工具链 | 1.27.3 |
| Caddy / xcaddy / Azure DNS 插件 | 2.11.7 / 0.4.7 / 0.6.0 |
| 控制平面与 Caddy 的 CertMagic | 0.25.6 |
| Azure azcore / azidentity | 1.23.3 / 1.15.0 |
| Azure DNS / Network SDK | 1.2.0 / 12.1.0（Network API 为 `2026-03-01`） |
| `x/crypto` / `x/net` / `x/text` | 0.58.0 / 0.62.0 / 0.43.0 |
| Caddy CEL / Chi / go-jose v4 | `cel.dev/cel-go` 0.33.1 / 5.5.0 / 4.1.6 |
| Caddy OpenTelemetry / gRPC / compress / smallstep crypto | 1.47.0 / 1.85.0 / 1.20.3 / 带本地 v4 迁移的 0.91.1 |
| Smallstep certificates | 带本地迁移测试/模块适配的 0.30.2 |
| Caddy QUIC / Prometheus client | 0.64.1 / 1.25.0 |
| 网关运行时 Alpine Linux / UI Alpine.js | 3.24.3 / 3.17.5 |
| 重建 socket proxy / 示例 httpbin | 运行于 HAProxy 3.4.7 的 0.5.0 / 使用 Go 1.27.3 构建的 2.26.0 |

两个二进制使用同一个固定 digest 的 Go/Alpine 基础镜像。Caddy 2.11.7 使用更名后的 CEL 模块，因此移除了原先不兼容的 `github.com/google/cel-go` 替换。OpenTelemetry 按兼容系列整体解析：核心与日志 API/SDK 为 1.47.0，日志 exporter 为 0.23.0，contrib 为 0.72.0。固定父模块即可带入匹配的 exporter 和 SDK，不逐项重复替换子模块。最新版检查也覆盖升级后新引入的间接模块，不仅检查原始依赖图。提交型模块经审阅后固定：SCEP 仅改文档，fallback roots 更新 CA 根证书包，RPC protobuf 快照与 API 快照对齐。两个 Go 依赖图仍相互独立，必须分别扫描；HTTPS 上游 Host 行为与 CertMagic 存储锁兼容性仍是回归门槛。

控制平面现使用 Azure Network SDK `/v12`，SecurityRules 请求采用 API `2026-03-01`。mock transport 回归保留实例级命名、所有权检查、无变化时不写、404 后创建、删除时已不存在、读取失败处理和规则序列化请求体。DNS 维持当前稳定版 SDK，保留 ETag 条件更新/删除。mock 测试不能证明真实 Azure（包括主权云等环境）的 API 可用性。控制平面清单中的匹配 quic-go 模块用于真实 HTTP/3 回归测试，不会链接进发布的控制平面可执行文件。不会仅为改变报告版本而强行把图级依赖加入可执行文件。

本地 JOSE 迁移前，AMD64 网关的 Trivy 0.76.1 扫描从 62 条包记录降为 5 条：三条 go-jose v3 公告和两条 OpenPGP 模块记录。下述迁移会真正移除链接的 v3 模块，而非隐藏或重命名。原始包版本匹配与证据过滤后的结果分别保留；适用告警为零不代表永久安全保证。

使用 Go 1.27.3 重新构建的 `govulncheck` 1.9.0 对 `./cmd/server` 未发现可达漏洞，仅剩模块级 OpenPGP 告警。安装扫描器应使用 `GOTOOLCHAIN=go1.27.3 go install golang.org/x/vuln/cmd/govulncheck@v1.9.0`；默认安装可能选择旧编译器，无法分析 Go 1.27 源码。此前 Caddy 的通配符“符号”结果不证明 OpenPGP 已被链接：剥离符号后的扫描可能退化到模块级精度。现在每次构建通过准确的源码导入图判定适用性。两个受控重建的配套镜像在此前数据库快照中均为零项，不代表永久安全保证。

### 本地 JOSE 迁移与证据绑定扫描

[源码补丁](../backend/patches/) 基于 Smallstep Crypto 0.91.1 与 Certificates 0.30.2，先核验固定 Go 模块校验和，再以零 fuzz 应用补丁。来源和 Apache-2.0 许可见 [NOTICE](../backend/patches/NOTICE)。审阅的基础是 [smallstep/crypto#1157](https://github.com/smallstep/crypto/pull/1157)，head 为 `00c45432f48558f92a6e7da6d885d94e90db4d7a`，但本地使用 **go-jose v4.1.6**，不是该 PR 中仍有漏洞的 v4.1.4。

兼容层保留全部期望 audience 校验、声明错误优先级、compact/JSON JWT builder 接口，并通过受支持的非嵌入 opaque signer API 保留 XEdDSA 签名/key ID，不放宽 go-jose 密钥检查。以前接受的 Ed25519 公私钥不匹配数据及长度不足的 HMAC 密钥现在会被拒绝，应替换无效密钥，而不是关闭校验。JSON JWT 解析要求一个受保护签名，拒绝无保护 Header 或多个签名。v4 移除 `RandReader` 后，加密测试改为往返验证。PKI、内部 CA、本地 ACME server 模块与 Azure DNS 均保留，没有通过删除 Caddy 能力降低扫描数。

每次构建由原生 [security-evidence 工具](../backend/cmd/security-evidence/) 对照实际目标二进制与准确源码依赖图，拒绝 OpenPGP 包导入，核验 JOSE v4.1.6/没有链接 v3，并将二进制哈希、目标架构、包/模块计数、上游校验和及补丁哈希写入 `/usr/share/gateway/security`，附带仅针对 OpenPGP 的 OpenVEX。补丁上游基础版本 SBOM 在扫描机上从该证据重建，不嵌入运行镜像，否则 Trivy 会把内嵌 SBOM 计为额外语言目标。单独扫描该 SBOM，避免本地替换的无版本构建元数据造成新的公告监测盲点。

使用[扫描包装脚本](../scripts/scan-image.sh)，输出目录必须尚不存在：

```sh
sh scripts/scan-image.sh gateway-jose-v4-check:20261030 /tmp/gateway-security-report
```

它锁定本地 image ID，只提取、不启动容器，核验两个二进制哈希及证据/VEX/SBOM 一致性，并拒绝额外的未核验 Go 二进制。输出保留 `raw.json`、`dependencies.json`、`filtered.json` 与证据；补丁源版本出现公告或过滤后仍有告警时返回失败。不要把 VEX 当成全局忽略文件，也不要直接用于其他镜像。它是可信构建的适用性记录，不是用于认证任意第三方镜像的签名证明。源码、插件、架构或二进制改变后都必须重新生成。`publish-multiarch.sh` 在两个已拉取候选晋升目标标签前执行该门槛；现在要求安装 Trivy，不会静默跳过扫描。

三次 Trivy 调用统一使用受控策略：禁用配置/忽略文件加载，包含无修复版本的告警，并保留全部严重级别（包括 UNKNOWN）。包装脚本清除继承的 `TRIVY_*` 设置，仅保留 `TRIVY_CACHE_DIR`、`TRIVY_DB_REPOSITORY`、`TRIVY_JAVA_DB_REPOSITORY`、registry 用户名/密码/token、超时及进度设置。代理、Docker 和自定义 CA 环境设置仍可使用。因此，全局过滤变量、外部 VEX 设置和当前目录的 `trivy.yaml`/`.trivyignore` 都不能削弱发布门槛；过滤扫描只接收已核验哈希的 VEX。本次策略隔离追加修复通过 41 项扫描/发布回归和真实 Trivy 同镜像正常/敌对环境对照：原始告警均保持两条 OpenPGP 记录，适用告警均为零。本次仅修改 shell 工作流，未重建镜像，也未执行 ARM64 运行验证。

这些是本地依赖补丁，不是上游正式发布，也没有更新 `latest`。只有上游版本已将链接的 v3 替换为修复后的 v4，且下游兼容性完成验证后，才能移除补丁。届时须重跑依赖单测、真实 Caddy HTTP/TLS/HTTP3/Host/鉴权/内部 CA/存储锁回归、目标架构证据核验及原始/适用性扫描；本地替换仍存在时，应持续审计固定的上游基础模块。

本次 JOSE 迁移验证通过：补丁后的 Crypto JOSE/Azure KMS 与 Certificates ACME/ACME API/StepCAS/authority/provisioner race 测试；使用实际发布形态 Caddy 的控制平面无缓存全量 Go race/vet（含 HTTP/3、鉴权、metrics、存储锁及不安装宿主机信任的隔离内部 CA 签发）；37 项 UI/发布/扫描 Node 回归；三个 Compose 配置；最终镜像桌面/390px 浏览器登录、安全策略保存、令牌轮换、注入 HTTP 503 及嵌套证书表单。最终 AMD64 原始扫描仅保留两条 `GO-2026-5932` 模块记录，没有 JOSE v3 或 OS 告警；绑定证据后的适用告警为零，补充 SBOM 扫描准确识别两个补丁上游基础版本，告警也为零。控制平面源码扫描无调用/导入级漏洞。ARM64 的 Caddy/控制平面交叉构建和独立无 OpenPGP 证据生成通过；宿主机缺少执行支持，未完成 ARM64 执行/完整镜像验证。此前配套服务/httpbin 检查属于历史记录，本次仅 JOSE 变更未重跑。未修改特权模拟配置，未运行真实云端/ACME、生产证书操作或破坏性 Compose E2E。

### 受控配套镜像构建

上游 socket-proxy 尚未用所需补丁重建，上游 httpbin 2.26.0 镜像也仍使用旧 Go 工具链。因此仓库提供 [Dockerfile.socket-proxy](../deploy/vm/Dockerfile.socket-proxy) 和 [Dockerfile.httpbin](../deploy/vm/Dockerfile.httpbin)。代理将固定 digest 的上游 v0.5.0 入口与 ACL 模板复制到固定 digest 的 HAProxy 3.4.9/Alpine 3.24.4，保留全部应用权限默认值、命令、root 用户及停止信号，不复制旧运行库。Httpbin 从固定版本的 Go 源码以 Go 1.27.4 重建，运行于 Alpine 3.24.4，仍使用 UID/GID 65532。

在开发机上为目标部署架构构建：

```sh
make docker-build-companions
docker save -o gateway-companions-20261203.tar \
  caddy-reverse-proxy-socket-proxy:0.5.0-haproxy3.4.9 \
  caddy-reverse-proxy-httpbin:2.26.0-go1.27.4
```

通过批准的方式传输归档，在目标主机执行 `docker load -i gateway-companions-20261203.tar`。生产 Compose 刻意**不包含构建步骤**，代理使用 `pull_policy: never`，启动前必须预载入已批准的镜像。可用 `SOCKET_PROXY_IMAGE` 选择批准的 registry 镜像，但也须提前 pull。示例配置提供本地构建定义，可用 `SOCKET_PROXY_IMAGE` 和 `HTTPBIN_IMAGE` 覆盖标签。现有多架构发布脚本仍只发布网关，不发布这些配套镜像。

### 配置更新安全性

安全策略、令牌轮换和证书策略更新与 Caddy 配置提交串行执行：使用已应用路由，确认 Caddy 加载后再落盘并公开新的管理状态。重载失败（包括确认丢失或请求取消）及落盘失败会触发旧运行配置恢复，并返回 HTTP 503，浏览器不会切换凭据。恢复失败会明确报错，需要运维介入；这是补偿式回滚，不是 Caddy 与文件之间的崩溃原子存储。后续健康检查/云端操作失败，不会撤销已提交的令牌轮换。

空路径和 `/` 现在统一规范化为空根前缀。CRUD、导入及 v1/v2/v3 文件加载都会拒绝重复根规则，合法的单根旧配置仍兼容。有歧义的旧文件会被保留并拒绝加载，不会静默去重。存在这种配置时，应在升级前用旧版 Console 删除冗余规则并 Apply，再备份状态。

## 依赖升级基线（2026-09-22）

| 组件 | 选定版本 |
|---|---|
| Go 构建/测试工具链 | 1.26.8 |
| Caddy / xcaddy / Azure DNS 插件 | 2.11.4 / 0.4.7 / 0.6.0 |
| 控制平面与 Caddy 的 CertMagic | 0.25.4 |
| Azure azcore / azidentity | 1.23.1 / 1.14.1 |
| `x/crypto` / `x/net` / `x/text` | 0.57.0 / 0.59.0 / 0.42.0 |
| 网关运行时 Alpine Linux / UI Alpine.js | 3.22.6 / 3.17.4 |
| Docker socket proxy / 示例 go-httpbin | v0.5.0 / 2.25.0 |

构建基础镜像与附属镜像均固定 tag 和 registry digest。控制平面的 `go.mod` 与 xcaddy 生成的模块依赖图相互独立，必须分别升级和扫描。Dockerfile 还固定了 Chi、compress、OpenTelemetry 和 gRPC 的安全修复版本，但没有锁定每个间接构建依赖。UI vendor 声明记录了 npm 来源及文件哈希。

Caddy 2.11 改变了 HTTPS 上游的默认 Host 行为。渲染器现在显式保留入口 Host 以维持兼容；用户显式设置的 Host 仍优先，TLS 验证保持启用。控制平面与 Caddy 的 CertMagic 版本保持一致，因为证书归档依赖其原生存储锁。后续升级应同步更新运行时版本断言，并重跑存储锁与真实 Caddy 测试。

本地验证通过：全量 Go race 与 vet，真实 Caddy HTTP/TLS/鉴权/Host/活动配置回归，Node 测试 6/6，以及 Alpine 3.17.4 浏览器 fixture 的登录、嵌套表单、证书筛选/归档确认、401/503 处理、桌面和 390px 布局。所有 Compose 文件渲染通过。隔离 socket proxy 使用模拟 Unix socket，允许 GET containers/info/networks，拒绝 POST create 和 GET secrets；示例 httpbin 健康与 GET 检查通过。未使用现有网关或真实 Docker socket。

安全结果是指定日期的快照，**不代表已通过生产安全发布门槛**：

- `govulncheck` 1.8.0 对 `./cmd/server` 未发现可达或已导入包漏洞，仍有仅模块级的 OpenPGP 告警。Trivy 0.74.0 对最终网关镜像的 OS 包扫描为零项（Alpine 3.22.6，共 18 个包）。
- 最终 Caddy 二进制仍报告 CEL 0.28.1 的 [GO-2026-6094](https://pkg.go.dev/vuln/GO-2026-6094)，涉及 `NativeTypes`/`ParseStructTag`。修复版 CEL 0.30.0 与 Caddy 2.11.4 的 interpreter API 编译不兼容。另有不再维护的 OpenPGP 包 [GO-2026-5932](https://pkg.go.dev/vuln/GO-2026-5932)，公告没有列出修复版本。二进制扫描不等于证明当前网关配置可触达漏洞；兼容修复与可达性评估仍待完成。
- 多架构发布时的 Trivy Go 包完整扫描还报告 `CVE-2026-81871`（中危，OTLP log gRPC exporter 0.19.0，修复版 0.21.0）和 `CVE-2026-81870`（低危，trace exporters/SDK，修复版 1.45.0）。AMD64 二进制与前一版字节完全一致，因此是本次新增记录的发现，而非架构改动引入的依赖。两个架构的发现相同，OS 包均无发现。Trivy 将 CEL 修复版列为 0.29.0，而 Go 公告列为 0.30.0，选择兼容修复前应核对差异。仅凭版本扫描不能证明实际可利用。
- 固定的 socket proxy 镜像仍含 OpenSSL `libcrypto3`/`libssl3` 3.5.7-r0：共 10 个不同 CVE，其中 1 个高危，分布于 20 条包级记录。Alpine 列出的修复版本为 3.5.8-r0。需要等待上游镜像更新，或明确批准维护重建镜像，不应直接替换为可变 nightly tag。
- 示例 httpbin 镜像没有 OS 扫描发现，但其 Go 1.26.5 二进制有 8 项标准库高危 CVE。该结果基于版本，并非调用链分析；相关修复从 Go 1.26.6 开始，需要上游重建。该示例不属于生产 Compose，不应对公网暴露。

下一最小步骤：解决或明确评估这些上游例外，重扫准确镜像后再进行授权的预发布演练。本轮未部署，未进行真实 Azure 集成、公网 ACME 续期、生产证书归档或会销毁示例栈的 E2E。演练前备份网关状态并保留旧镜像，在预发布环境验证 HTTPS Host、证书清单和续期后再安排生产升级。

## 核心运行时变量

| Variable | Default | Meaning |
|---|---|---|
| `GATEWAY_PROFILE` | `vm` | 部署配置档；当前只支持 `vm`。 |
| `GATEWAY_DEPLOYMENT_MODE` | `container-socket` | UI/运行时部署标识：`container-socket` 或 `azure-vm`。启动脚本会显式设置。 |
| `GATEWAY_ADMIN_TOKEN` | `change-me` | 管理 API 和受保护路由的管理员令牌。必须为 32–512 个 `A-Z a-z 0-9 . _ ~ -` 字符；示例值会被控制平面拒绝，并由 `start.sh` 替换。 |
| `GATEWAY_ADMIN_TOKENS` | empty | 可选的逗号分隔多令牌 allowlist。每个令牌遵循相同策略。 |
| `GATEWAY_AUTH_REQUIRED` | `true` | 为 `/api/*` 启用令牌认证。 |
| `GATEWAY_RECONCILE_SECONDS` | `30` | 周期性协调间隔，单位秒（1–86400）。存在草稿时后台仍协调已应用快照；只有手动 Apply 才激活草稿。 |
| `GATEWAY_CONFIG_FILE` | `/config/platform.example.json` | 容器内 JSON 平台配置文件。环境变量会覆盖它。 |
| `GATEWAY_ROUTES_FILE` | `/data/platform/routes.json` | v3 磁盘封装，保存 desired/applied 两份 v2 资源及版本号；旧路由与 Docker bind 仍使用兼容适配层。 |
| `GATEWAY_STATE_DIR` | `/data/platform` | 平台状态目录。 |
| `GATEWAY_CADDY_DATA_DIR` | `/data/caddy` | Caddy 证书和运行时数据。生产环境应持久化。 |
| `GATEWAY_CERTIFICATE_FILE` | `/data/platform/certificate.json` | Console 管理的证书设置，原子保存；POSIX 文件系统上创建权限为 `0600`。 |
| `GATEWAY_INTERNAL_SOURCE_RANGES` | RFC1918、回环、IPv6 私网/链路本地 | 允许访问 `internal` 路由的逗号分隔 IP/CIDR。经 Docker userland proxy 转发的连接（例如宿主机回环连接，或 IPv6 客户端访问仅 IPv4 的发布端口）来源会显示为 `172.16.0.0/12` 内的 Docker bridge 网关；若 `internal` 路由可经发布端口访问，请收窄此列表或关闭 `userland-proxy`。 |

## 监听地址与管理访问

| Variable | Default | Meaning |
|---|---|---|
| `GATEWAY_CONTROL_LISTEN` | `:8080` | 容器内管理 API/UI 监听地址。默认监听全部接口是为了让 Docker 发布端口；只应发布到宿主机回环地址。 |
| `GATEWAY_MANAGEMENT_HOST` | empty | 可选公网管理 UI 主机名，通过 Caddy 在 80/443 暴露。登录静态资源公开，`/api/*` 由管理 API 鉴权；参与 Azure DNS/NSG 协调。 |
| `GATEWAY_HTTP_LISTEN` | `:80` | 容器内 Caddy HTTP 监听地址。 |
| `GATEWAY_HTTPS_LISTEN` | `:443` | 容器内 Caddy HTTPS 监听地址。 |
| `GATEWAY_CADDY_ADMIN_ENDPOINT` | `unix://<GATEWAY_STATE_DIR>/caddy-admin.sock` | 本地 Caddy Admin API 地址。默认 Unix socket 权限为 `0600`；显式配置的 `http://` 地址必须保持仅回环。 |

默认建议：保持 `GATEWAY_MANAGEMENT_HOST` 为空，通过 SSH 隧道、VPN、Bastion、Tailscale 或 WireGuard 访问 UI。

SSH 示例：`ssh -N -L 127.0.0.1:18080:127.0.0.1:8080 user@gateway`；限制可登录 SSH 的来源。保留 API 认证：宿主机仅发布回环端口，不能阻止同 Docker 网络的容器访问容器内部监听器。不要向业务用户分发管理员令牌。连接不同网关时使用不同本地端口。Console 只在页面内存中保存令牌，移除旧浏览器存储中的令牌；退出或收到 401 会清空会话数据，重新加载页面后须登录。

启用管理域名要求 `auth.required=true` 且至少配置一个管理员令牌，否则渲染拒绝。管理路由优先于用户路由，同一域名的用户路由不会被渲染。管理端响应带有防嵌入、`nosniff` 和 `no-referrer` Header，JSON 请求体限制为 1 MiB。Caddy 只在内部生成的回环管理代理上保留凭据；普通 protected 业务路由仍在转发前移除网关凭据。Console 遇到普通 HTTP 503 会显示错误并保留令牌；401 才要求重新登录。

HTTP 与 HTTPS 使用独立 Caddy server，包括自定义端口；同一重叠端点的协议冲突会被拒绝。HTTPS 路由从默认 HTTP 入口重定向到实际 TLS 端口，且优先匹配显式 HTTP 路由。相同域名、相同路径有多个 TLS 端口时，重定向优先选择 443，否则选择最小端口，与规则顺序无关。

紧凑格式的 Caddy 配置（含发现路由）在渲染、加载和回读时统一限制为 8 MiB，超限候选在变更 Caddy 前被拒绝。大规模部署升级前请确认大小；启动时也会渲染已应用快照。

## 路由 UI 字段语义

Console 使用 Listener、Backend Pool 和 Routing Rule 组合一条路由：

- 后端池通常每行只填写一个地址，不带协议和端口。支持 `10.0.0.5` 这样的私网 IP、网关可达的公网 IP，以及 `ex.example.com` 这样的 DNS 名称。DNS 名称由网关运行环境解析，每个地址都必须从该环境网络可达。HTTPS 后端的证书必须能校验所使用的地址或主机名。
- 路由规则中的后端协议和端口由池内所有目标共用。API 和迁移层为旧路由保留单目标端口覆盖能力，但新建 Console 配置应使用路由规则的共享端口。
- 后端地址决定 Caddy 连接到哪里，默认不会改变传入 HTTP `Host`。按前端域名路由的应用应把**后端 Host Header**留空；代理到要求自身域名的外部虚拟主机时填写 `ex.example.com`。
- 路由路径前缀留空或填写 `/` 均匹配该 Listener 的所有路径，两者统一保存为空前缀，不能在同一 Listener 上作为两条根规则共存。填写 `/api` 时匹配 `/api` 和 `/api/...`；Caddy 转发到上游时会保留此前缀。
- 健康检查路径可以留空。留空时使用 `health.defaultPath`，默认是 `/`；HTTP 2xx 和 3xx 视为健康。如果服务的 `/` 返回 404，应填写真实的就绪路径，例如 `/healthz`。探针失败只标记状态，不会停止代理或撤销 DNS。
- `public` 允许任何能访问 Listener 的客户端，但仍受全局安全基线约束；`protected` 还要求提供已启用的网关令牌 Header；`internal` 只允许直接客户端 IP 位于 `gateway.internalSourceRanges`，且不参与托管公网 DNS/NSG 协调。其他暴露模式值会被拒绝，而不是当作 public。
- Caddy 的 HTTP 反向代理会自动处理 HTTP 或 HTTPS 上的 WebSocket Upgrade，不需要单独的路由规则 WebSocket 开关。

Listener、后端池、规则、旧路由 API 和 Docker 绑定的修改先保存为草稿。在 Console 查看差异再确认。`GET /api/changes?mode=apply`（或 `rollback`）返回脱敏差异、被忽略的规则及预计变更的 DNS、NSG 端口、证书域名。预览仅使用本地配置与已采样的发现结果，不查写 Azure、不请求证书、不加载 Caddy。确认使用 `POST /api/changes/apply` 和 `{"mode":"apply","reviewId":"…"}`（反向预览使用 `rollback`）。HTTP 409 表示必须重新审阅。`POST /api/changes/discard` 使用同一 apply 预览丢弃草稿，不切换流量；取消导入时恢复原先的本地草稿。

`POST /api/reconcile/retry` **只重试已应用快照**，包括云同步失败后的重试。启动、周期协调和即时安全/令牌/证书更新也不会夹带草稿。兼容入口 `POST /api/reconcile` 仍发布当前期望快照。Caddy 确认丢失或落盘失败时，系统尝试恢复事先读取的实际运行配置。只有加载与本地提交均成功才报告 `committed`；`runtimeUnconfirmed` 表示恢复无法确认，应重试已应用配置并检查就绪状态与确认修订。云同步失败不撤销已提交的配置。

v3 路由文件以一次原子替换保存 desired/applied 两份快照。普通草稿重启后仍保留但不会生效。升级前请备份状态：旧 v1/v2 文件无法识别历史未应用草稿，迁移时只能把当前文件内容作为已应用基线。旧程序不能读取 v3；降级前须恢复兼容备份。配置 ZIP 中的资源格式仍为 v2。

v3 新增可选的上一成功路由快照，跨重启保留，无实际变更的协调不会覆盖它。不识别可选字段的 v3 旧程序下次写入时可能丢失回滚点。没有草稿时才能回滚；回滚发布一个**新**修订，恢复上一版监听器、后端池及规则。如果会恢复已退役的不可迁移上游 Header，系统拒绝回滚，应使用当前凭据准备草稿。回滚不还原管理凭据、签发策略、私钥、已签发证书、实例归属或远端云状态。

仪表盘读取最近状态，不扫描 Docker 或证书库存。可查看构建版本/提交、期望/已应用/运行确认修订及确认时间。可选的 `GATEWAY_IMAGE_DIGEST` 只接受部署方已核实的 `sha256:…`，不接受标签。无法确定的信息显示未知。进入**证书**页时采样库存，只有当前策略管理且可明确归属的证书才触发到期提醒；采样时间不等同实时 TLS 探测或续期承诺。

健康探测最多 8 个并发请求，每轮有 10 秒整体预算，同时保留配置的单请求超时。结果顺序不变，任一上游失败即标记该路由不健康。新配置加载不等待旧一轮探测或云操作完成；新一轮取消旧检查，仅当前代次可发布状态，Azure 操作另行串行执行。

## 运行日志

**日志**页面合并展示 `GET /api/logs` 返回的近期网关/Caddy 运行日志与 `GET /api/audit` 返回的持久化配置审计事件，支持按级别、来源筛选，并可搜索消息或结构化字段。运行日志使用有界内存环形缓冲区：最多 1000 条、序列化数据总量最多 8 MiB、每个输入行最多 64 KiB；达到任一上限时自动淘汰最旧记录，网关进程重启后全部清空。因此它适合近期排障，而不是长期留存。审计读取从文件末尾按 64 KiB 块逆向查找足够的有效记录，保持时间顺序并跳过损坏行；单行超过 1 MiB 会报错。当前审计文件即将超过 10 MiB 时会重命名为 `<file>.1`（替换上一代）；读取会跨两个文件，最多返回 500 条事件。更早的历史不会保留，如需更长留存请在外部归档。API 只返回结构化消息，不提供任意文件读取能力。

来源筛选默认选择**路由活动**。该视图会显示 Caddy HTTP 访问事件，合并路由、Listener、Backend Pool、Routing Rule、应用、回滚、丢弃、配置导入及协调相关的持久化审计事件，并显示路由协调的 WARN/ERROR 运行日志。每条访问事件摘要会直接展示客户端 IP、请求方法与目标、命中的 Listener 和 Routing Rule、Backend Pool 与实际选中的 upstream、响应状态及耗时。**详情**和搜索仅使用选定字段，不含任意 Header 和查询字符串。选择**全部来源**或某个精确来源仍可查看其他 Caddy 与控制平面日志。筛选只改变 Console 展示，不会删除记录；启用审计持久化后，路由与协调审计事件可跨重启保留，而 HTTP 访问事件及其他 `gateway/*`、`caddy/*` 运行日志会在重启时清空。

## Console 管理的设置

**安全**页面编辑全局请求基线、内部路由来源范围和受保护路由令牌 Header 策略，并在保存后立即重新加载 Caddy。**设置**页面编辑期望 Deployment、Azure 集成参数和管理员登录令牌。不切换部署模式时，保存操作保留期望的 Docker 发现设置；修改 Docker 发现设置需要重启。

Console 管理的设置会原子保存到 `/data/platform/settings.json`，POSIX 文件系统权限为 `0600`。它会覆盖配置文件和环境中相应字段的值。请保护此文件：移除整个文件会重置所有这些设置，并可能重新启用旧环境令牌。令牌丢失时请使用[停机替换令牌流程](#安全加固与依赖刷新2026-12-03)。

安全策略会立即应用；新管理员令牌也立即生效并使旧令牌失效。Deployment 和 Azure 改动保存为下次进程启动配置，因为 Docker 发现、凭据和 Azure SDK 客户端都在启动时构造。Console 切换 Deployment 不会修改 Docker 网络模式、挂载、宿主机端口发布或 VM 基础设施；启动方式也必须满足所选拓扑。

### 配置压缩包迁移

**设置 > 配置文件**会导出按日期命名的 `caddyproxy_config_yyyymmdd.zip`。压缩包固定且仅包含四个 JSON 文件：

| 文件 | 内容 |
|---|---|
| `manifest.json` | 格式版本、导出时间、固定文件清单，以及明确的“不含秘密/证书材料”标记。 |
| `routes.json` | Listener、Backend Pool 和 Routing Rule。 |
| `settings.json` | Console 管理的 Deployment、Azure、安全及相关设置，已移除认证秘密。 |
| `certificate-policy.json` | 签发者、域名、续期与 DNS challenge 策略，已移除 Azure 客户端密钥。 |

压缩包绝不包含已签发证书、私钥、Caddy 数据、管理员令牌、附加认证 Header 值、Azure 客户端密钥、Azure 实例身份、运行日志或审计日志。导入保留目标实例现有秘密值与资源所有权。

导入同时保留目标的管理认证要求。上游 Header 不默认视为公开数据：仅支持 `Host` 的已知占位符（`{http.request.host}`、`{http.reverse_proxy.upstream.hostport}`、`{upstream_hostport}`）与 `X-Forwarded-Proto: http|https`。其他值会阻止导出/导入，提示只列字段名。不要为导出而删去线上路由所需的 Header；应准备独立脱敏副本，发布前在目标本地配置并审阅必需值。

导入只接受上述固定文件集；重复、嵌套、未知、符号链接、超限、JSON 格式错误或含未知字段的条目都会被拒绝。系统会先校验路由与设置，并完整渲染候选 Caddy 配置，再暂存任何内容。成功导入只替换可编辑的内存草稿，不写入路由、设置或证书文件，也不重载 Caddy。状态 API 会返回 `configurationImportPending`；草稿等待应用期间，系统会阻止有冲突的设置、安全和证书修改。

查看导入的路由、设置和证书策略差异后再确认。Caddy 接受候选配置后，网关逐文件原子替换并确认应用版本。返回的持久化错误会保留草稿供重试，并触发旧文件与旧 Caddy 配置恢复；恢复失败会明确报错。这不是跨文件的崩溃原子事务：导入前保留备份，进程在落盘中途崩溃后应恢复一组一致状态。证书申请在重载后异步开始，Apply 不等待签发。Deployment 和 Azure 设置仍需重启进程，相关客户端与拓扑才生效。

对应的认证 API 为：`GET /api/settings/configuration` 导出；以 `application/zip` 请求体调用 `POST /api/settings/configuration` 导入。压缩包上传上限为 8 MiB，解压后 JSON 总计上限为 4 MiB，单文件上限为 1 MiB。导出使用同一份一致快照，单文件超限时返回 HTTP 409，不生成不可导入的压缩包。导入失败时，原本不存在的设置和证书文件也会恢复为不存在，避免覆盖环境变量。

## 请求安全基线

网关默认对所有显式路由、自动发现路由和公网管理路由启用轻量请求安全基线。它使用 Caddy 原生匹配器和处理器，不是 SQL 注入或 XSS 规则引擎。**安全**页面编辑的就是下列环境变量对应的全局策略。

| Variable | Default | Meaning |
|---|---|---|
| `GATEWAY_SECURITY_ENABLED` | `true` | 全局启用请求安全基线。 |
| `GATEWAY_SECURITY_MAX_REQUEST_BODY_BYTES` | `10485760` | 请求体字节上限；`0` 关闭全局请求体限制。 |
| `GATEWAY_SECURITY_DENIED_METHODS` | `TRACE,CONNECT` | 以 405 拒绝的逗号分隔 HTTP 方法。 |
| `GATEWAY_SECURITY_DENIED_PATH_PREFIXES` | `/.git,/.env` | 以 403 拒绝的逗号分隔路径前缀。 |
| `GATEWAY_SECURITY_ALLOWED_CIDRS` | empty | 可选的直连客户端 IP/CIDR allowlist，范围外请求返回 403。 |
| `GATEWAY_SECURITY_BLOCKED_CIDRS` | empty | 以 403 拒绝的直连客户端 IP/CIDR blocklist。 |

`remote_ip` 判断直接连接 Caddy 的对端地址，不读取不可信的转发请求头。在网关前还有负载均衡器时，启用 CIDR 策略前必须确认它会保留源地址。blocklist 优先于 allowlist；全局与路由级 allowlist 会累积，因此同时配置时请求必须满足两者。

显式路由可以通过持久化 JSON 或路由 API 添加限制并覆盖请求体上限：

```json
{
	"security": {
		"maxRequestBodyBytes": 52428800,
		"additionalDeniedMethods": ["M-SEARCH"],
		"additionalDeniedPathPrefixes": ["/private"],
		"allowedCidrs": ["10.0.0.0/8"],
		"blockedCidrs": ["10.0.0.5"]
	}
}
```

路由级请求体上限为正数时替换全局值，省略或设为 `0` 时继承。只有确实需要绕过整套基线的路由才应将 `security.disabled` 设为 `true`。`GATEWAY_SECURITY_ENABLED=false` 时所有路由覆盖均不生效。Console 的“平台”页面和 `/api/status` 都会显示当前全局策略。

## 证书策略

| Variable | Default | Meaning |
|---|---|---|
| `GATEWAY_CERTIFICATE_ISSUER` | `letsencrypt` | 证书签发器策略：`letsencrypt`、`zerossl` 或 `custom`。历史兼容值 `default` 仍会映射到 `letsencrypt`。 |
| `GATEWAY_CERTIFICATE_EMAIL` | empty | ACME 联系邮箱。生产环境建议配置。 |
| `GATEWAY_CERTIFICATE_STAGING` | `false` | issuer 为 `letsencrypt` 时使用 Let's Encrypt staging。 |
| `GATEWAY_CERTIFICATE_CA_DIRECTORY` | empty | 自定义 ACME CA directory URL。仅 `custom` 需要并使用此值，切换到其他签发机构会清空。依赖该覆盖地址时须显式选择 `custom`。 |
| `GATEWAY_CERTIFICATE_SUBJECTS` | empty | 显式申请的逗号分隔域名，包括 `*.example.com`。 |
| `GATEWAY_CERTIFICATE_RENEWAL_WINDOW_RATIO` | `0.3333333333333333` | 剩余多少比例的证书有效期时进入续期窗口。必须大于 `0` 且小于 `1`；`0.5` 会早于默认值开始续期。 |
| `GATEWAY_CERTIFICATE_DNS_PROVIDER` | empty | DNS challenge 提供商，当前支持 `azure`。 |
| `GATEWAY_CERTIFICATE_AZURE_SUBSCRIPTION_ID` | empty | 权威 Azure DNS Zone 所在订阅。 |
| `GATEWAY_CERTIFICATE_AZURE_RESOURCE_GROUP` | empty | 权威 Azure DNS Zone 所在资源组。 |
| `GATEWAY_CERTIFICATE_AZURE_AUTHENTICATION` | `managedidentity` | `managedidentity` 或 `appregistration`。 |
| `GATEWAY_CERTIFICATE_AZURE_TENANT_ID` | empty | App Registration 认证所需租户 ID。 |
| `GATEWAY_CERTIFICATE_AZURE_CLIENT_ID` | empty | App Registration 认证所需客户端 ID。 |
| `GATEWAY_CERTIFICATE_AZURE_CLIENT_SECRET` | empty | App Registration 认证所需密钥，建议在 Console 输入以避免 shell history。 |

“证书”页面的后端接口为 `GET/PUT /api/certificate` 和 `POST /api/certificate/refresh`。策略变更先用已应用路由重载 Caddy，再原子写入 `GATEWAY_CERTIFICATE_FILE`。加载或保存失败会触发旧运行配置恢复；刷新不强制签发。已保存设置会在重启后恢复。客户端密钥会持久化，但 API 永不回传。启用 Azure DNS 协调后，证书中留空的订阅、DNS Zone 资源组和认证方式会根据匹配的已配置 DNS Zone 自动补全；显式填写的证书值不会被覆盖，NSG 资源组也绝不会被当作 DNS Zone 资源组。

Caddy 会在托管证书到期前自动续期。续期要求网关和 Caddy 运行时保持工作、`/data/caddy` 持久化，并且配置的 HTTP-01、TLS-ALPN-01 或 DNS-01 验证仍可使用。Console 的“启用提前续期”会把续期窗口比例设为 `0.5` 并重新应用策略；CA 的 ACME Renewal Information（ARI）及 Caddy/CertMagic 调度仍可能影响实际续期时间。“重新加载 TLS 配置”只应用当前策略，不会强制续期。

“证书”页面右侧扫描 `GATEWAY_CADDY_DATA_DIR/certificates/**/*.crt`，并根据 Caddy 已接受的 `/config/`，而非可编辑或已保存的策略，分类为“当前策略管理”“历史：通配符已覆盖”“历史：当前未引用”或“管理状态未知”。分类依据是域名匹配，不代表每份磁盘证书正在对外服务，也不证明仍使用其签发者。未知、手动加载、动态管理及不支持的运行配置会禁止归档。历史证书保留独立有效期详情，不再把进入预计续期窗口作为当前续期失败告警。窗口按所选策略的有效期比例估算，并非 Caddy 的 ARI 调度时间。“刷新状态”不重载 Caddy、不请求签发；私钥内容始终不会返回。

近期签发/续期事件从最近 1,000 条运行日志缓冲记录中提取，最新在前，最多 50 条，显示操作、结果、域名、宽泛的错误分类，以及 Caddy 明确报告的重试时间。为避免泄露凭据，不展示原始 ACME 错误及任意日志字段。这是近期观测，不是持久历史或未来执行承诺：重启和缓冲区淘汰会丢失事件，没有事件也不能证明续期正常。DNS、权限、连接与 CA 错误的详细原因应在受限运行日志中检查。

### 归档历史证书

“归档证书”调用 `POST /api/certificate/archive`，提交清单中的不透明 `id`、`fingerprintSha256` 与 `confirm: true`，不会吊销、强制续期或永久删除材料。服务端在配置提交锁内复核当前运行配置，并使用 CertMagic 的签发锁及存储清理锁。对受影响的具体 TLS 域名，本地握手必须返回另一份域名匹配且未过期的证书；无法握手或仍返回目标指纹会阻止归档。该检查不验证公网信任链或吊销状态。当前管理域名、未知配置、待应用的配置导入、符号链接、文件变化、非标准或不完整目录均会拒绝。按钮表示可进入服务端检查，并不保证归档成功。

仅允许将恰好包含同名 `.crt`、`.key`、`.json` 三件套的标准目录，原子移动到 `GATEWAY_CADDY_DATA_DIR/certificate-archive/<随机ID>/materials`。父目录权限为 `0700`，`0600` 清单记录原相对目录、指纹和归档时间。移动前后均核对文件身份及内容；不一致时尝试恢复，否则明确报告需要人工恢复。归档不会自动清空，仍含私钥，必须纳入受保护的备份。此功能面向单实例、本地文件系统部署：禁止与其他 Caddy 实例共享存储，也不要同时绕过控制面修改 Admin API 或文件。仅绑定非回环地址的自定义监听器，以及通配符路由的握手检查，需要人工审查。

恢复时先停止网关，备份完整数据目录，检查归档清单和指纹，再将 `materials` 移回同一 Caddy 数据根目录下记录的原相对目录。绝不覆盖已有目录或更新的证书，冲突须人工处理。保留严格的属主与权限，然后重启并检查 TLS 和日志。不要用归档/恢复触发续期；不保证整机断电持久性或多实例归档协调。

通配符域名必须使用 DNS-01。需要根域名时同时添加 `*.example.com` 与 `example.com`，选择 Azure DNS，并使用 Let's Encrypt 或自定义 ACME；Caddy 的 ZeroSSL issuer 不接受可配置 DNS challenge。Azure 身份需要权威 Zone 上的 `DNS Zone Contributor`。显式配置 `*.example.com` 后，`a.example.com` 这类具体 HTTPS 路由 Host 会写入 Caddy 的 `automatic_https.skip_certificates`，直接使用通配符证书，不再触发单独申请。如果显式域名列表同时包含通配符和具体域名，仍会管理两者，不会擅自去重。策略切换后旧文件可能保留，不能据此认定仍在重复申请或续期失败。通配符只覆盖一级标签，不覆盖 `example.com` 或 `a.b.example.com`。通配符证书域名与通配符路由 Host 仍相互独立；精确 Host 路由会优先于 `*.example.com`。

## Docker 发现标签

`vm` 配置档会从正在运行的容器读取以下标签。

| Label | Required | Example | Purpose |
|---|---:|---|---|
| `caddy.enable` | Yes | `true` | 启用路由导入。 |
| `caddy.host` | Yes | `webui.example.com` | 公网主机名。 |
| `caddy.port` | No | `8080` | 上游容器端口。 |
| `caddy.health_path` | No | `/healthz` | 上游 HTTP 健康检查路径。 |
| `caddy.websocket` | No | `true` | 兼容旧配置的提示字段。Caddy 会自动代理 WebSocket Upgrade，生成的代理配置不依赖该标志。 |
| `exposure.mode` | No | `public` | `public`、`protected`、`internal` 三者之一。其他值会跳过自动路由并给出警告。 |

没有 `caddy.enable=true` 的容器仍会显示在发现列表中，但网关容器自身会被排除。UI 也可以手动绑定已发现容器；手动绑定必须明确选择容器端口与上游协议，会保存为显式路由，且不要求容器携带标签。

自动路由只从网关与工作负载的共享网络选择地址，按网络名称确定性排序。Compose 服务名只作为共享自定义网络的回退，不用于默认 bridge。无法通过容器 hostname 识别网关或没有可达共享网络地址时，会跳过自动路由并返回警告。host-network 上游须使用显式路由。

## Docker 发现变量

发现失败或无法识别网关时，显式路由继续生效，并沿用上次成功的 Docker 采样（如有）。仪表盘会报告发现异常。Azure 同步（含 DNS 和 NSG 清理）暂停，直到重新获得有效的容器列表；成功采样的自动路由可以为空。

| Variable | Default | Meaning |
|---|---|---|
| `GATEWAY_DOCKER_ENABLED` | `true` | 启用本地 Docker 发现。独立 Azure VM 脚本会显式设为 `false`；显式路由不受影响。 |
| `GATEWAY_DOCKER_SOCKET` | `/var/run/docker.sock` | 网关容器内 Docker socket 路径。示例会只读挂载宿主机 socket。 |
| `GATEWAY_DOCKER_ENDPOINT` | empty | 可选 Docker socket proxy HTTP 地址，例如 `http://docker-socket-proxy:2375`。 |

如果希望通过受限 Docker socket proxy 发现容器，而不是直接挂载 `/var/run/docker.sock`，使用 `make compose-up-proxy`。

## Azure DNS 与 NSG

| Variable | Default | Meaning |
|---|---|---|
| `GATEWAY_AZURE_ENABLED` | `false` | 通过 `DefaultAzureCredential` 启用 Azure 协调。在 Azure 上应使用托管身份。 |
| `GATEWAY_AZURE_MANAGE_DNS` | `true` | 为公开/受保护路由创建、更新、清理由网关管理的 Azure DNS A 记录。 |
| `GATEWAY_AZURE_MANAGE_NSG` | `true` | 为公网 Listener 端口创建、更新或删除由网关管理的 VM NSG 规则；默认入口和 ACME 会继续保留 80/443。 |
| `GATEWAY_AZURE_SUBSCRIPTION_ID` | empty | Azure 订阅 ID。也接受 `AZURE_SUBSCRIPTION_ID`。 |
| `GATEWAY_AZURE_RESOURCE_GROUP` | empty | DNS Zone 的默认资源组。 |
| `GATEWAY_AZURE_DNS_ZONE` | empty | 兼容旧配置的单个 Azure DNS Zone。 |
| `GATEWAY_AZURE_DNS_ZONES` | empty | `{name,resourceGroup}` JSON 数组；Host 使用最长匹配 Zone 后缀。 |
| `GATEWAY_AZURE_NSG_RESOURCE_GROUP` | `GATEWAY_AZURE_RESOURCE_GROUP` | Network Security Group 所在资源组。 |
| `GATEWAY_AZURE_NSG_NAME` | empty | `vm` 配置档中用于公网 Listener 入站规则协调的 NSG 名称。 |
| `GATEWAY_AZURE_NSG_PRIORITY` | `120` | 托管 VM NSG allow 规则优先级（100–4096）。 |
| `GATEWAY_AZURE_NSG_SOURCE_PREFIXES` | `*` | 托管 VM NSG allow 规则来源 CIDR 前缀，多个值用逗号分隔。`*` 是为公网入口和 ACME HTTP-01 有意保留的默认值；只有在明确所有客户端及 ACME 验证路径时才应收窄。 |
| `GATEWAY_PUBLIC_IP_ADDRESS` | empty | DNS 管理存在公网路由时必填的 VM 公网 IPv4。不会再自动使用公网出口 IP。 |

托管身份所需角色：

- 在 DNS Zone 或其上级作用域授予 `DNS Zone Contributor`。
- 启用 NSG 协调时，在 NSG 或其上级作用域授予 `Network Contributor`。

独立 VM 部署通过 `az vm create --assign-identity` 创建系统分配托管身份；角色授权仍由运维人员显式完成。网关使用 `DefaultAzureCredential`，因此 Console 不需要配置托管身份密钥。“配置完整”只校验必需 ID 和名称是否存在。

在 **设置 > Azure 集成** 中，**检查权限**会针对每个已配置 DNS Zone 和目标 NSG 查询 `Microsoft.Authorization/permissions`。它只读验证 DNS A 记录及 NSG Security Rule 协调所需的有效 `read`、`write`、`delete` 操作，不会修改资源。检查使用当前运行进程中由 `DefaultAzureCredential` 选中的身份：在 VM 上通常是托管身份，本地运行时可能是 Azure CLI 或其他开发者凭据。新增或修改的角色分配可能需要数分钟传播；传播完成后再重试检查。检查成功表示 ARM 有效操作满足要求，Reconcile 仍是端到端运行验证。

Reconcile 会写入期望 A 记录、列出网关托管 A 记录用于清理、等待 NSG 规则操作完成，并在平台页报告数量、警告或 Azure API 错误。它不是针对无关 DNS 记录或 NSG 规则的通用漂移监控器。

清理行为：

- DNS 清理只删除同时具有 `managed-by=ai-docker-farm-gateway` 和当前 `gateway-instance-id` 的 A 记录。更新、删除携带读取时的 ETag；新建使用 `If-None-Match: *`，412 会报错而不会降级为无条件覆盖。本实例内容未变的记录不重复写入。
- 删除、禁用路由或将其改为 `internal` 后，下一次协调会移除对应托管 DNS 记录。
- upstream 健康失败只记录在路由状态中，不会删除 DNS；需要撤回 DNS 时应禁用或删除路由，避免探针造成 DNS 缓存抖动。
- NSG 规则由本实例的 `public/protected` 路由共享；名称带实例 ID 后缀，描述必须标识同一归属。端口集合变化时更新，内容未变不重复写入；无公网路由且未设管理域名时删除。优先级冲突由 Azure 返回，不覆盖其他规则。NSG SDK 不提供 DNS 式条件写入保证。

### 所有权与升级

启用 Azure 的网关在 `GATEWAY_STATE_DIR/azure-instance-id` 创建稳定随机身份，文件权限为 `0600`。恢复同一逻辑网关时须保留；克隆独立网关时，在启动克隆前仅删除克隆的身份文件以生成新归属。不要让独立实例使用相同身份或共享状态目录。配置 ZIP 不转移资源所有权。

未知归属、其他实例的 DNS 记录不会被自动接管。只有通用 `managed-by` 标记的旧记录会保留；期望域名与其冲突时返回所有权错误。如确需迁移，先停止旧写入者、备份 DNS 和本地状态，确认每条记录属于此网关，再通过 Azure 管理流程显式添加本实例的 `gateway-instance-id` 元数据。接管后不在期望路由集合中的记录可能被清理，迁移前须审阅完整集合。

旧固定 NSG 规则 `Allow-AIDockerFarm-Gateway-HTTPHTTPS` 会保留。先为新实例规则选择空闲优先级，验证入站连通性，再确认无其他网关依赖后手工删除旧规则。直接复用旧规则优先级可能产生 Azure 冲突。移除旧访问规则是显式运维操作，不会自动进行。

## VM 部署说明

新建独立 Azure VM 时，运行 `make azure-vm-deploy`，或使用 [deployment.zh-CN.md](deployment.zh-CN.md) 中的 `curl`/`wget` 命令从 Cloud Shell 调用 `deploy/vm/deploy.sh`。脚本会交互选择区域、VNet、子网、VM 规格和磁盘，安装 Docker，关闭本地 Docker 发现，使用 host network 启动网关，将管理端绑定到 `127.0.0.1:8080`，并输出 IP、托管身份、管理员令牌、SSH 命令与管理隧道。

脚本完成后，手工配置 DNS A 记录、显式路由、后端 NSG/防火墙访问、证书策略及 Azure DNS 角色分配。脚本不会修改这些资源。

已有或同机 Docker VM：

1. 需要 Azure DNS 或 NSG 协调时，为 VM 分配托管身份。
2. 授予上方 Azure 角色。
3. 通过 Tailscale、WireGuard、Bastion、VPN 或等价私有路径保持管理访问私有。
4. 使用 `IMAGE=<已发布镜像> DOCKER_NETWORKS=<network1,network2> ./start.sh start` 启动。

启用 Azure NSG 协调后，网关会管理 80/443 及已启用公网 Listener 端口的入站访问。即使路由请求，也不会开放 8080、实际配置的控制端口或 Caddy Admin 的 TCP 端口。`start.sh` 和独立 VM 部署都会把管理 UI 绑定到宿主机 `127.0.0.1:8080`。标准“容器 + Docker Socket”部署只发布 80/443，除非运维人员显式增加宿主机端口映射。

## 运行时探针

- `/livez` 在 Go 控制面运行时返回成功。
- `/readyz` 仅在 Caddy 子进程通过启动时的 Admin API 检查（HTTP 200 且配置是可读 JSON）并保持运行时返回成功。管理监听器失败时网关以非零状态退出。
- `/healthz` 是 `/readyz` 的兼容别名。

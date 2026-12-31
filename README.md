# PPanel 节点端

部署在代理服务器上的节点程序，用 Go 编写。它从服务端拉取节点配置和用户列表，承载代理流量，并把心跳、在线用户和流量用量上报给服务端。

> 本项目基于 PPanel 修改制作。

## 支持的功能

### 代理协议

一个节点可以同时运行多个协议实例。

- **xray-core**
  - VLESS
  - VMess
  - Trojan
  - Shadowsocks
  - TUIC
  - Hysteria
  - Hysteria2
  - AnyTLS
- **Mieru**（基于 Mieru 官方包 `github.com/enfein/mieru/v3` 集成）
  - Mieru
- **Nowhere**（NW3，Go 原生实现）
  - Nowhere

VLESS、VMess、Trojan 支持 `tcp`、`ws`、`grpc`、`httpupgrade`、`splithttp`、`xhttp` 传输，以及 `tls`、`reality` 安全层。

### Alyra 共享监听和服务 ID 校验

在 PPanel 的节点「Alyra 转发 → 高级选项」按绑定开启，默认关闭，不需要本地设置或更换订阅 UUID。请先升级 ppnode 和 Alyra 控制面、入口、主备中继及出口，确认节点状态已上报。反向代理应透传请求头 `X-Node-Alyra-Ingress` 和用户列表响应头 `X-Node-Alyra-Revision`；联动策略、对应订阅权限与应用确认只通过 HTTP JSON / JSON SSE 传输。控制面的 gRPC 仅在 Alyra 内部使用。

- ppnode 启动或切换监听后，立即为每个已启动的协议实例（包括 Mieru）上报支持能力，无需先开启校验或产生流量。状态心跳独立于流量上报，间隔最多 60 秒。面板超过 3 分钟未收到能力上报时，暂不允许启用校验。能力上报不等于策略生效，后者还需确认具体服务和策略版本。
- 同一协议实例可供多个节点使用。TCP 在握手前处理一次 PROXY v2，UDP（包括 QUIC）逐报文处理。每个 `svc_id` 使用独立的协议认证范围，共享物理监听、订阅速率和设备限制。仅已获该线路权限的订阅可用；设备准入与在线上报使用通过校验的原始 IP，回包仍发往实际转发对端。
- 有 ID 时只匹配该服务；未知、重复 ID 或非法头直接拒绝。没有 ID 的连接仅可使用同一监听上关闭校验的节点所授权的订阅，不信任未验证头中的 IP。所有节点关闭校验时保持原接收行为。
- `svc_id` 是线路标识而非密码。需要信任客户端 IP 时，应从部署侧限制可访问落地端口的来源；ppnode 不另配出口 IP 白名单。回滚前先在 PPanel 关闭联动并等待两端同步，不要只降级其中一个组件。

### 用户与流量

- 定时从服务端拉取用户列表，只更新有增删变化的用户。
- 定时上报心跳、在线用户和流量。等待流量上报响应时，代理转发和用户更新继续运行；未确认的流量与新积累的流量合并后重试。
- 按用户限速，以及设备数限制与在线设备准入。
- 退出前上报剩余流量；更换核心时流量队列保留。

### 证书

- 通过 ACME 自动签发证书，支持 DNS 和 HTTP 验证，到期自动续期并触发热重载。
- 未配置 ACME 时生成自签名证书。
- 向服务端上报自签名证书的 SHA-256 指纹。

### 配置与重载

- 监听配置文件变化并自动重载。
- 只修改单个协议实例时，仅热重载该实例的监听，其他协议保持运行。
- 共享的核心配置变化时，走完整的实例替换流程；替换失败会回滚到旧实例。
- 启动和重载前校验服务端下发的配置，不合法的配置不会生效。

### 运维

- `ppnode` 管理脚本：安装、启动、停止、重启、状态、日志、开机自启、更新、卸载。
- 一键安装脚本支持 Debian、Ubuntu、CentOS/RHEL、Alpine、Arch Linux 和 SLES 12 及以上版本。
- 按组件输出日志，可配置日志等级、输出文件和访问日志。
- 可选的 pprof 端口，仅监听本机回环地址。
- 提供 Dockerfile。

## 本地开发

### 安装到服务器

```bash
wget -N https://raw.githubusercontent.com/lolitia-connect/node-backend/master/scripts/install.sh && bash install.sh
```

也可以在命令中直接给出连接参数，跳过交互式询问：

```bash
sudo bash install.sh --api-host https://panel.example.com --server-id 1 --secret-key <SECRET>
```

`--server-id` 与 `--secret-key` 来自管理端「服务器管理」中创建的记录。安装完成后配置文件位于 `/etc/PPanel-node/config.yml`。

## 服务端下发更新

节点启动时先通过 HTTP 获取配置和用户，再连接 `GET /v1/server/downlink/events`。服务端用 SSE 下发 JSON 格式的服务器配置、各协议实例的用户和在线设备数、更新命令。只有首份完整快照成功应用后，节点才停止 HTTP 轮询。状态、流量、在线上报、设备准入和更新回执仍使用 HTTP POST。

- 反向代理需透传 `text/event-stream`、关闭响应缓冲，读取超时应大于实际心跳间隔。服务端默认每 10 秒发送一次 SSE 心跳帧（不是 TCP keepalive）；管理端可在全局节点配置中设置间隔，也可为单台服务器覆盖，允许范围为 1–30 秒。服务端通过 Redis 通知变更，每 30 秒补发在线设备数，每分钟补发完整快照。
- SSE 断开、首份快照超过 API 超时、快照应用失败或连续 60 秒无事件和心跳时，节点按原拉取间隔轮询配置、用户和在线列表，并立即查询更新命令，之后每 30 秒查询一次。
- 节点独立重试 SSE（退避 1、2、4 秒，最长 30 秒）。重连会补发最新快照和待处理命令；同一命令只执行一次，回执重试不阻塞其他下发。

管理后台「服务器」列表的「更新服务器」操作会通过上述 SSE 下发最新版本更新指令。无需 gRPC 或节点入站连接。SSE 下行需要节点安装包含该功能的版本，较旧版本需要先手动更新一次。

节点先在当前程序目录暂存并验证新二进制，再原子替换运行文件，同时保留 `.previous` 备份。新进程完成启动并收到服务端确认后才清理备份。下载或校验失败不影响运行中的旧版本；新版本启动失败时，节点恢复并重新执行旧二进制。若启动失败回执暂时无法送达，旧版本会重试回执，而不是重复安装失败的版本。

## 常用命令

| 命令 | 说明 |
| --- | --- |
| `ppnode` | 显示管理菜单 |
| `ppnode status` | 查看状态 |
| `ppnode start` / `ppnode stop` / `ppnode restart` | 启动、停止、重启 |
| `ppnode log` | 查看日志 |
| `ppnode generate` | 重新生成配置文件 |
| `ppnode update` | 更新到最新版本；`ppnode update <tag>` 安装指定的 Release 标签 |
| `ppnode update_shell` | 单独更新管理脚本 |
| `ppnode uninstall` | 卸载 |

手动更新时，旧服务继续运行，直到发布包通过 SHA-256 校验、解压和版本检查，且管理脚本通过语法检查。随后原子替换各文件，保留现有配置、证书、服务定义和自启设置。原先停止的服务不会被启动。

运行中的服务只在切换时重启。新版会在监听启动后通知脚本，旧版则通过 systemd/OpenRC 确认运行状态。文件替换或启动检查失败时，脚本恢复原文件，必要时重启旧版本，并返回非零退出码。手动更新和管理后台下发的更新不会同时替换程序。

从源码构建并运行：

```bash
go build -v -o ./output/ppnode -trimpath -ldflags "-s -w -buildid="
./output/ppnode server --config /etc/PPanel-node/config.yml
```

## 配置

```yaml
Log:
  # 日志等级，可选: debug, info, warn(warning), error
  Level: warn
  # 日志输出位置，可以是文件路径，留空时使用 "stdout"（标准输出）
  Output:
  # 访问日志路径，例如 logs/access.log，写 none 时关闭访问日志
  Access: none

Api:
  # 服务端 API 地址，例如 "https://api.example.com"
  ApiHost: https://api.example.com
  # 服务器唯一标识
  ServerID: 1
  # 通讯密钥，用于验证请求合法性
  SecretKey: your-secret-key
  # 请求超时时间（单位：秒）
  Timeout: 30
  # ACME 账户通知邮箱；使用 dns/http 自动签发证书时建议填写
  ACMEEmail:
  # 可选 ACME Directory URL，例如 Pebble 或 Let's Encrypt staging
  ACMECADirURL:
```

除上述字段外，还可以设置 `PprofPort` 开启 pprof。以哪种协议、端口和传输方式运行，由服务端下发的节点配置决定，不在本地配置文件中设置。

节点程序使用简短的全小写英文日志消息，以 `component` 和 `node_tag` 标识来源，计数和错误等信息使用结构化字段。日志不应包含请求查询参数、响应原文或凭据。代理核心和访问日志保留自身格式。

## 目录结构

```
node-backend/
├── cmd/           # 命令行入口：server、version
├── api/           # 与服务端通信的客户端和协议定义
├── conf/          # 配置文件读取与监听
├── core/          # xray-core 封装、各协议入站配置
├── node/          # 节点控制器：用户同步、流量上报、证书、Mieru 节点
├── limiter/       # 用户限速与设备数限制
├── pkg/nowhere/   # Nowhere（NW3）协议实现
├── common/        # 日志、流量计数等公共代码
└── scripts/       # 安装脚本和 ppnode 管理脚本
```

## 许可证

本项目采用 [MPL-2.0 许可证](LICENSE)。

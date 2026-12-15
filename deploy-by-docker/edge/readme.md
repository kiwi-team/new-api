# Caddy 入口运维

**改域名和发布后端都不需要构建新的 Caddy 镜像。** 域名由 Compose 在创建容器时传入，路由由宿主机挂载的 Caddyfile 提供。两个 `new-api` 实例由 systemd 管理，平时同时接收请求。以下命令在服务器的 `deploy-by-docker/edge/` 目录执行。

| 变更 | 生效方式 |
| --- | --- |
| 修改 `.env` 中的 `NEW_API_DOMAIN` | 用现有镜像重新创建 CrowdSec 和 Caddy，使告警策略和站点同时使用新域名 |
| 调整模型接口的错误响应策略 | 按下文校验 Compose 配置并重新创建 CrowdSec |
| 修改 Caddyfile 中的路由、端口或超时 | 校验配置并执行 `caddy reload` |
| 更新 `new-api` 二进制 | 在 Caddy 逐台摘流，再更新对应的 systemd 服务 |
| 修改 Dockerfile 中的 Caddy 版本、CrowdSec 插件版本或编译模块 | 执行 `docker compose build caddy`，再执行 `docker compose up -d --no-deps caddy` |

部署文件见 [Compose 配置](docker-compose.yml)、[Caddyfile](caddy/Caddyfile) 和 [Dockerfile](caddy/Dockerfile)。

## 修改域名

1. 将新域名的 A 记录指向服务器公网 IPv4。如果发布了 AAAA 记录，也要确保该 IPv6 能访问这台服务器。确认公网 TCP 80、443 已放行，Caddy 会自动为新域名申请和续期证书。证书保存在 `caddy_data` 卷中。[Caddy 自动 HTTPS](https://caddyserver.com/docs/automatic-https)
2. 编辑本目录的 `.env`，例如将域名一行改为 `NEW_API_DOMAIN=api-new.example.com`。值只填主机名。保留现有的 `CROWDSEC_BOUNCER_KEY`。如果后端配置了 `SESSION_COOKIE_TRUSTED_URL` 或第三方登录回调地址，同步更新其中使用旧域名的项。后端环境变量可随下文的逐台重启生效。
3. 在 CrowdSec 已运行、Caddy 镜像已存在的服务器上执行以下命令。先让新域名的 CrowdSec 策略生效，再切换 Caddy。Compose 会保留命名卷。单入口容器切换时会有短暂中断，已有 SSE 和 WebSocket 连接需要重连。[Docker Compose 容器更新行为](https://docs.docker.com/reference/cli/docker/compose/up/)

   ```bash
   docker compose config -q &&
     docker compose up -d --no-deps --no-build --force-recreate --wait crowdsec &&
     docker compose up -d --no-deps --no-build --force-recreate caddy
   ```

4. 将下面的域名换为实际值，验证证书和后端响应。确认新地址可用后，再更新调用方的 API 地址。需要回退时，将 `.env` 改回旧域名，重新执行第 3 步。

   ```bash
   docker compose exec -T caddy printenv NEW_API_DOMAIN
   docker compose logs --tail=50 caddy
   curl -fsS https://api-new.example.com/api/status | jq -e 'select(.success == true) | .data.version'
   ```

**需要给客户端留迁移时间时**，可以先在 Caddyfile 的站点行临时并列新旧两个域名，各自列出 `http://` 和 `https://` 地址，然后按下一节热重载。这样可以在旧域名继续服务时签发和验证新证书。客户端迁移完成后，将 `.env` 设为新域名，把站点行恢复为仓库中的单域名写法，再执行第 3、4 步。

## 热重载 Caddyfile

在发布用的 Bash 终端中定义以下函数。每次编辑并保存 `caddy/Caddyfile` 后，运行 `reload_edge`。校验和重载都使用容器内带 CrowdSec 插件的 Caddy。若命令失败，保留运行中的后端，修正磁盘配置后重试。[Caddy 配置重载](https://caddyserver.com/docs/running#docker-compose)

```bash
reload_edge() {
  docker compose exec -T caddy caddy validate --config /etc/caddy/Caddyfile &&
    docker compose exec -T caddy caddy reload --config /etc/caddy/Caddyfile
}
```

## 手动管理 CrowdSec 黑白名单

将 [crowdsec-ip.sh](crowdsec-ip.sh) 放在服务器的 `docker-compose.yml` 同一目录。脚本使用宿主机的 Bash、Python 3 和 Docker Compose。以下命令各自独立执行，把示例 IP 换成实际 IPv4 或 IPv6 地址。

```bash
./crowdsec-ip.sh ban 203.0.113.10         # 加黑，默认 30 天。封禁 1 天可在 IP 后加 24h
./crowdsec-ip.sh unban 203.0.113.10       # 解除这个 IP 的单独封禁
./crowdsec-ip.sh allow 203.0.113.10       # 加入 trusted_ips，条目长期有效
./crowdsec-ip.sh unallow 203.0.113.10     # 从 trusted_ips 移除
./crowdsec-ip.sh blacklist                # 查看当前本机封禁，附加 --all 可包含中央 API 的封禁
./crowdsec-ip.sh whitelist                # 按名单列出所有白名单 IP 和网段
```

已有多份白名单时，先用 `./crowdsec-ip.sh whitelist` 查 IP 属于哪份。例如，`./crowdsec-ip.sh unallow 203.0.113.10 trusted_ips_weilai` 只移除这份名单中的该条目。`allow` 也可在 IP 后指定名单名。

加白时，CrowdSec 会清除该 IP 已有的单独封禁。要把它改为黑名单，先从所属白名单移除，再运行 `ban`。如果 IP 仍命中其他白名单或受信任网段，`ban` 会提示命中的名单和条目。`unban IP` 会保留覆盖该 IP 的网段封禁，该 IP 以后也仍可触发自动封禁。[CrowdSec 白名单说明](https://docs.crowdsec.net/docs/local_api/centralized_allowlists/)

**清空黑名单**可执行 `./crowdsec-ip.sh unban --all`。该命令立即移除本机所有来源的 `ban` 决策，包括网段封禁和中央 API 下发的封禁，保留白名单和其他类型的决策。清空后仍可能触发或收到新的封禁。

名单变更直接写入 CrowdSec 数据卷，重启后保留。Caddy 每 15 秒同步一次封禁，无需重启服务。

## 调整 API 接口的 CrowdSec 策略

`NEW_API_DOMAIN` 上符合下表方法和路径的请求，无论返回什么状态码，都不参与 CrowdSec 自动封禁。4xx、5xx 仅用于错误告警，其他响应在采集时跳过。Caddy 仍保留所有访问日志。

| 方法 | 接口 | 匹配路径 |
| --- | --- | --- |
| POST | OpenAI、Claude | `/v1/chat/completions`、`/v1/responses`、`/v1/messages`、`/v1/embeddings` |
| POST | Gemini 原生 | `/v1/models/{model}` 和 `/v1beta/models/{model}` 后接 `:generateContent` 或 `:streamGenerateContent`，支持 `?alt=sse` |
| POST | 图像、视频 | `/v1/images/generations`、`/v1/images/edits`、`/v1/videos`|
| GET | 视频任务查询 | `/v1/video/generations/{task_id}`，任务 ID 为单个路径段 |
| POST | 决策、音频、SystemOne | `/v1/decisions`、`/v1/audio/speech`、`/v1/audio/transcriptions`、`/v1/systemone` |
| GET | WebSocket 握手 | `/v1/responses`、`/v1/realtime`、`/v1/live/sessions` |

Caddy 记录最终响应状态，上游凭据失效和网关自身的鉴权失败在这些入口上都适用此策略。同一 IP 访问登录、管理或其他路径时，那些事件仍单独参与正常检测。已有封禁和其他来源的封禁仍由 Caddy 执行。WebSocket 成功升级后的协议错误不产生新的 HTTP 响应。

**调整范围。** 在 [acquis.yaml](acquis.yaml) 的 `transform` 中按 HTTP 方法修改路径清单。匹配时忽略查询参数。匹配的错误由[解析器](crowdsec/relay-error-parser.yaml)提取 IP、方法、路径和状态码，再交给[告警规则](crowdsec/relay-error-scenario.yaml)。该规则按 IP 统计，短时间内出现 6 次错误即可告警，`remediation: false` 保证默认处置策略不会为此告警创建封禁。[CrowdSec 日志采集与转换](https://docs.crowdsec.net/docs/log_processor/data_sources/intro/#transform)

**发布。** 将本目录的 `docker-compose.yml`、`acquis.yaml` 和 `crowdsec/` 一起同步到服务器的 edge 目录，保留服务器的 `.env`。从旧的 403 策略升级时，如曾在 `relay_403_profile.content` 中合入其他自定义处置规则，将这些自定义规则单独挂载到 `/etc/crowdsec/profiles.yaml.local`。执行以下命令重建 CrowdSec，等待本地 API 就绪。

```bash
docker compose config -q &&
  docker compose up -d --no-deps --no-build --force-recreate --wait crowdsec &&
  docker compose exec -T crowdsec cscli lapi status
```

**核对结果。** 从第一条命令中选择发布后的一条告警，把 `123` 换成告警 ID。明细中的 `relay_method`、`relay_path`、`relay_status` 对应实际请求。该告警应没有关联的 `ban`；第三条命令可核对客户 IP 当前是否有其他封禁。

```bash
docker compose exec -T crowdsec cscli alerts list --since 24h --scenario local/new-api-relay-errors
docker compose exec -T crowdsec cscli alerts inspect 123 -d
docker compose exec -T crowdsec cscli decisions list --ip 203.0.113.10
```

**回滚。** 撤回单个接口时，把它从 `acquis.yaml` 对应方法的清单移除。要让所有请求恢复常规检测，删除整个 `transform` 块。同步修改后的文件，再执行上述发布命令。历史告警和已有封禁保存在原数据卷中。

## 滚动发布两个后端

示例沿用仓库中的实例映射。发布前用 `systemctl show -p ExecStart oneapi.service oneapi2.service` 核对实际路径。现有 `deploy-mixrouter-new.sh` 的摘流逻辑依赖 Nginx worker，Caddy 部署使用下面的流程。

| 端口 | systemd 服务 | 二进制路径 |
| --- | --- | --- |
| `3000` | `oneapi.service` | `/data/www/one-api/oneapi` |
| `3001` | `oneapi2.service` | `/data/www/one-api2/oneapi` |

发布前确认两个实例均健康，且其中任意一个能承接发布期间的全部流量。两者应使用同一业务数据库、相同的会话和加密密钥，并保留各自的节点身份和后台任务配置。若新版带数据库迁移，先备份并验证新旧版本能同时读写迁移后的数据库。master 启动时会执行迁移。不兼容的变更需要分阶段迁移或维护窗口。

```bash
set -o pipefail
for port in 3000 3001; do
  curl -fsS "http://127.0.0.1:$port/api/status" |
    jq -e 'select(.success == true) | .data.version'
done
```

### 1. 让 3001 接收新请求，排空 3000

在 `caddy/Caddyfile` 中只改本地双实例的 `reverse_proxy` 行，保留块里的负载均衡、请求头和超时配置。改成下面这一行后执行 `reload_edge`，确认成功再继续。

```caddyfile
reverse_proxy 127.0.0.1:3001 {
```

直连 **3000** 查询该实例的活跃 relay 请求。下面使用管理员账号签发、具有 `log:read` 权限的个人访问令牌。凭据通过标准输入交给 curl。

```bash
read -rsp '管理员个人访问令牌: ' admin_pat
printf '\n'
relay_active() {
  printf 'Authorization: Bearer %s\n' "$admin_pat" |
    curl -fsS --max-time 5 -H @- "http://127.0.0.1:$1/api/status/test" |
    jq -er 'select(.success == true) | .http_stats.active_connections | numbers'
}
relay_active 3000
```

间隔几秒复查，确认连续返回数字 `0`，再停止该实例。鉴权失败、超时或空输出都表示本次检查无效。已有 SSE 和 WebSocket 会继续占用原实例。当前 `stream_close_delay 1h` 给 WebSocket 留出重载后的排空窗口，超过窗口仍在线的连接可能断开。若到达发布等待期限仍有活跃请求，暂停发布并保留进程。[Caddy 流式连接行为](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy#streaming)

### 2. 替换 3000 的二进制，直连验证新版

将 `release_binary` 改为已经上传并核对过校验和的新版 Linux 二进制路径。在已摘流、已排空的实例上执行。记录 `previous` 的实际路径，供本次发布回滚使用。

```bash
release_binary=/var/tmp/oneapi.new
unit=oneapi.service
binary=/data/www/one-api/oneapi
port=3000
previous="$binary.before-$(date +%Y%m%d-%H%M%S)"
printf '旧版本备份: %s\n' "$previous"

sudo cp -a -- "$binary" "$previous" &&
  sudo install -m 0755 -- "$release_binary" "$binary.next" &&
  sudo systemctl stop "$unit" &&
  sudo mv -fT -- "$binary.next" "$binary" &&
  sudo systemctl start "$unit"
```

`systemctl stop` 触发应用的优雅停机。应用的 `SHUTDOWN_TIMEOUT_SECONDS` 默认是 120 秒，systemd 的 `TimeoutStopSec` 应给应用停机和最后的数据落盘留足时间。

```bash
systemctl is-active "$unit"
curl -fsS "http://127.0.0.1:$port/api/status" | jq -e 'select(.success == true) | .data.version'
journalctl -u "$unit" -n 30 --no-pager
```

确认版本号与本次发布一致，再用测试令牌**直连该端口**发一次常用模型的流式请求，观察首个事件和结束事件。有 Realtime 业务时也验证一次 WebSocket 握手。任一检查失败，保持流量在健康实例上。

### 3. 让 3000 接流，更新 3001，最后恢复双实例

1. 将同一行改为 `reverse_proxy 127.0.0.1:3000 {`，执行 `reload_edge`。从公网域名验证请求正常后，按第 1 步用 `relay_active 3001` 确认旧实例排空。如果此时新版在公网表现异常，立即把上游切回仍在运行的 3001 并重载，此轮发布到此暂停。
2. 对 3001 重复第 2 步。将 `unit`、`binary`、`port` 分别换成 `oneapi2.service`、`/data/www/one-api2/oneapi`、`3001`，为这个实例单独备份并直连验证。
3. 恢复原行 `reverse_proxy 127.0.0.1:3000 127.0.0.1:3001 {`，执行 `reload_edge`。核对两个端口都返回目标版本，公网流式请求正常后执行 `unset admin_pat`。

**回滚**也按单实例进行。先让另一个健康实例承接流量，摘除并排空要回滚的实例。在确认数据库兼容旧版后，使用该实例对应的 `unit`、`binary` 和备份路径执行以下命令。直连检查旧版恢复后，再将它加入 Caddy 上游。

```bash
sudo cp -a -- "$previous" "$binary.rollback" &&
  sudo systemctl stop "$unit" &&
  sudo mv -fT -- "$binary.rollback" "$binary" &&
  sudo systemctl start "$unit"
```

# prod 合并 main 冲突解决记录 · 2026-12-13

本次处理的是已开始的合并。合并前 `prod` 为 `7681417c1`，参与合并的 `main` 为 `eb34206a1`，共同祖先为 `3a407cc9b`。Git 索引最初有 44 个冲突文件。下表记录两侧都有改动时保留的行为，以及需要在自动合并文件中配套修复的部分。

## 原始冲突与处理

| 范围 | 原始冲突文件 | 合并结果 |
| --- | --- | --- |
| 构建与依赖 | `Dockerfile`、`Dockerfile.dev`、`go.mod` | 采用 Go 1.26.12。生产镜像在构建机原生平台运行 Bun 和 Go，后端按目标平台交叉编译。两个 Dockerfile 下载依赖前均复制三个本地模块清单，根模块保留本地替换和双方所需依赖。同步修正 `.dockerignore`，使 `pluginkit` 源码和嵌入文件进入构建上下文。 |
| 错误响应与通知 | `common/utils.go`、`controller/billing.go`、`controller/plugin_protocol.go`、`middleware/utils.go`、`service/user_notify.go` | 对外错误先清理网络地址，再按站点规则重写并附请求 ID。保留 `toio_api_error`、插件协议错误格式、中间件提前退出时的错误日志，以及通知限额可由调用方识别的错误类型。无请求 ID 时同样清理对外错误。 |
| 分组、价格与管理路由 | `controller/group.go`、`controller/pricing.go`、`router/api-router.go`、`router/access_token_scope_test.go` | 公开分组读取支持匿名访问，指定其他账户仍执行服务端权限检查。价格读取禁用缓存，价格写入、删除、迁移保持 Root 限制。性能汇总接入现有数据路由组。请求预览的五个管理入口补上显式令牌规则，保留原有 Root 和令牌范围检查。 |
| 渠道选择和重试 | `controller/relay.go`、`middleware/distributor.go`、`middleware/task_plugin.go`、`middleware/task_plugin_test.go`、`service/channel_select.go`、`model/ability.go` | 保留大文件、Key 显式计划、全局模型及默认路由的优先级。按实际选中的渠道执行普通或插件协议，重试重新设置渠道状态。插件读取按分组和固定渠道筛选。Redis 故障沿用现有回退，请求取消和超时按各自状态返回。 |
| 数据、日志和钱包 | `model/task.go`、`model/user.go`、`controller/log_export_test.go` | 钱包继续执行带余额条件的即时写入并刷新缓存。按任务终态判断轮询，进度已到 100% 的非终态任务继续轮询；成功但待结算的任务只补结算，不进入超时失败队列。保留旧日志数据、唯一约束、IP 权限和数据库故障响应验证。 |
| 插件运行时与接口 | `pkg/jsplugin/registry.go`、`pkg/jsplugin/routing.go`、`pluginkit/fetch.go`、`pluginkit/json_state.go`、`pluginkit/v1.d.ts`、`pluginkit/v1.md`、`relay/channel/task/jsplugin/adaptor.go`、`relay/channel/task/jsplugin/submit_stream.go` | 公共契约迁入独立的 `pluginkit`。New API 沿用渠道 76，任务插件沿用 78。控制台保留路径、非幂等提交、提交错误透传、请求状态、视频存储和待结算能力均移到新调用链。普通 fetch 每次 4 MiB、每钩子累计 8 MiB；仅返回音频时长的无凭证 GET 使用独立的 15 MiB 单响应上限，通过宿主回调解析音频。 |
| 视频插件 | `plugins/tasks/alibaba/plugin.js`、`plugins/tasks/kling/plugin.js`、`plugins/kling_responses_test.go` | Alibaba 保留 HappyWan、Prime 和地区变体，以及显式时长、自动预留和输入输出分开结算。保留普通 Wan 模型自己的时长上限。Kling 保留版本 1.3.0 和延迟结算，接入横向及纵向 4:3 尺寸。用实际插件入口验证提交、轮询和计费用量。 |
| 上游协议和流式转换 | `relay/channel/aws/relay-aws.go`、`relay/channel/claude/relay-claude.go`、`relay/channel/gemini/relay-gemini.go`、`relay/helper/stream_scanner.go`、`relaykit/dto/openai_response.go` | Bedrock SDK 继续记录响应正文并识别已开始的流。Claude 原生转 Chat 的用量包含缓存读写、保留思考签名，内部保留原始计费快照。Gemini 保留工具调用和独立签名、内联媒体及上游用量更新，流结束只发一次 finish。SSE 同时保留下游写超时、首个有效负载判定和计时。 |
| 前端翻译 | `web/src/i18n/locales/` 下的 `en.json`、`fr.json`、`ja.json`、`ru.json`、`vi.json`、`zh-TW.json`、`zh.json` | 按共同祖先逐键比较新增、删除和修改；法语及俄语的 “Review changes” 使用 prod 现有术语。七种语言各有 9,070 个相同的键。同步旧入口的 `zh-CN.json`。 |

## 自动合并后发现的问题

- Gemini 转 Chat 时，宿主和新转换器都可能输出结束帧。让转换器独占该格式的结束帧，并保留只有签名或用量更新的上游帧。通过真实 HTTP 处理路径检查工具调用、签名、用量、结束帧及落库的完整 SSE 正文。回归用例为 `TestGeminiChatThoughtSignaturesRoundTrip`、`TestGeminiToOpenAIStatefulStreamTerminal` 和 `TestGeminiFileRequestLoggingDatabaseMatrix`。
- GORM 的公开错误包装使重复键失去分类，导致过期配置写入无法返回 HTTP 409。在方言入口同时保留原始错误、GORM 分类和对外脱敏文本。修复独立 SQLite 日志库的初始化调用。回归用例为 `TestStoredOptionManagement` 和 `TestLogExportDatabaseMatrix`。
- 新插件路由保留 prod 控制台的 `/request-debug` 命名空间，插件键校验也保留宿主已有的 `/toio` 路由前缀。路由开关测试使用项目的渠道编号常量，覆盖启用、禁用及恢复默认后的真实保存载荷。
- 系统设置查询钩子移除重复的 `enabled` 属性。告警分页回归改为检查滚动区与页脚的共同容器，适配新布局。Seeduplex 测试提供真实的已启用渠道，覆盖实时准入和结算。模型价格测试在合并前的 prod 上也有两个失败，本次按已存在的价格编辑契约修正断言：只编辑单价时不写入原本未配置的计费模式。

## 验证与复现

根模块采用生产镜像使用的 `CGO_ENABLED=0`。依赖一致性使用 `go mod tidy -diff`。Go 的三个独立模块分别在各自目录使用 `GOWORK=off` 构建和测试。前端类型检查和生产构建使用 Dockerfile 固定的 Bun 1.4.4。

```sh
export CGO_ENABLED=0
go mod tidy -diff
go build ./...
go test -p 4 ./... -count=1
for module in relaykit tokenkit pluginkit; do
  (cd "$module" && GOWORK=off go build ./... && GOWORK=off go test ./... -count=1) || exit 1
done
(cd web && bun run i18n:sync && bunx --package bun@1.4.4 bun run build:check)
```

使用实际 SQLite **3.50.4**、MySQL **8.0.46**、PostgreSQL **18.7** 和独立日志库 ClickHouse **25.8.33.6**。运行时将 `TEST_MYSQL_DSN`、`TEST_POSTGRES_DSN` 和相应的 `AUDIT_*_DSN` 指向隔离实例。配额矩阵使用空库，分离日志计时测试另配 `TEST_LOG_MYSQL_DSN` 和 `TEST_LOG_POSTGRES_DSN`。各组命令按顺序运行。

```sh
go test ./model -count=1 -v -run '^Test(QuotaDataPersistenceDatabaseMatrix|UnfinishedTaskQueriesDatabaseMatrix|MigrationSchemaStability|ExactAccountEmailLookup)$'
for dialect in sqlite mysql postgres; do
  TEST_TASK_DB_DIALECT=$dialect go test ./controller -count=1 -v -run '^Test(TaskBillingAttributionDatabase|ImmediateTaskSettlementDatabase|ExecuteTaskSubmission.*)$' || exit 1
done
go test ./controller -count=1 -v -run '^Test(LogExportDatabaseMatrix|RequestLogIPDatabaseMatrix|LogIdentityLookupDatabaseMatrix|PricingPublicationDatabaseMatrix)$'
go test ./controller -count=1 -v -run '^Test(PluginReadDatabaseMatrix|ProviderChannelManagementDatabaseMatrix|ErrorLogUpstreamRequestIDDatabaseMatrix|RequestPolicyRoutingDatabaseMatrix|ChannelAffinityRetryPriorities|RequestTimingDatabaseMatrix)$'
go test ./middleware -count=1 -v -run 'TestRouteTaskPluginEndpoint'
go test ./relay -count=1 -v -run '^TestGeminiFileRequestLoggingDatabaseMatrix$'
for dsn in '' "$TEST_MYSQL_DSN" "$TEST_POSTGRES_DSN"; do
  OPTIONS_TEST_DSN="$dsn" go test ./router -count=1 -v -run '^TestStoredOptionManagement$' || exit 1
done
```

以上矩阵覆盖配额累计全部字段和退款、UID/场景/项目/计划隔离、提交时归属、追加和退款、按状态轮询、插件选择、重试优先级及错误日志。日志导出在四种引擎上分别从空库和 RC45 代表性旧结构启动，连续初始化两次，检查数据和适用的约束。Gemini 请求日志另外覆盖 RC51 旧结构。管理路由验证覆盖 PAT 路由策略和既有 Root 检查。权限核对参考 [OWASP ASVS 5.0.0](https://owasp.org/www-project-application-security-verification-standard/)、[Authorization Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Authorization_Cheat_Sheet.html)、[Authentication Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html) 和 [Session Management Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html)。

前端用 Vitest 执行 272 个测试文件，3,289 个用例通过。另有 11 个文件使用 `node:test`，按仓库约定逐文件用 Bun 运行，56 个用例通过。可在 `web/` 用以下 Bash 命令复现分组。

```bash
exclude=()
while IFS= read -r suite; do
  bun test "$suite" || exit 1
  exclude+=(--exclude "$suite")
done < <(rg -l "from 'node:test'" src | sort)
bun run test --maxWorkers=4 "${exclude[@]}"
```

根模块构建及全套 Go 测试通过。三个独立模块的构建和测试通过。前端类型检查、生产构建、翻译键集合检查和本次修改的查询钩子及测试文件的定向 lint 通过。

生产和开发 Dockerfile 均在 Linux/arm64 完成镜像构建，两个镜像的 `--help` 均正常退出并输出命令帮助。首次构建受 Podman 虚拟机层存储空间限制，复验使用宿主临时目录挂载依赖和编译缓存。另从实际经过 `.dockerignore` 过滤的构建上下文，以生产 PGO 参数生成了静态 Linux/arm64 可执行文件。

```sh
podman build --layers=false -v "$mod_cache:/go/pkg/mod" -v "$build_cache:/root/.cache/go-build" -v "$bun_cache:/root/.bun/install/cache" -v "$web_modules:/build/web/node_modules" -f Dockerfile -t localhost/merge-prod-check .
podman build --layers=false -v "$mod_cache:/go/pkg/mod" -v "$build_cache:/root/.cache/go-build" -f Dockerfile.dev -t localhost/merge-dev-check .
podman run --rm --network=none localhost/merge-prod-check --help
podman run --rm --network=none localhost/merge-dev-check --help
```

上述四个缓存变量均为可写的临时目录绝对路径。最终 `git ls-files -u` 为空，`git diff --cached --check` 通过。冲突解决结果已暂存，保留本次合并供提交。

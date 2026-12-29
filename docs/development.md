[首页](../README.md) / 开发维护

# 开发、测试和发布

源码使用 Go 1.27.3 或以上，在 macOS、Linux 开发。需要 Make、Bash、tar 和 shasum。测试用的竞态检测器还需要可用的本地 C 工具链。首次构建需获取 Go 模块，运行离线测试无需真实 GitHub 或云凭据。

```sh
make build
./spot-ci demo
make test
make docs-check
```

[Makefile](../Makefile) 优先使用项目中的 `.local/go/bin/go`，否则使用 PATH 中的 Go。可通过 `make GO=/path/to/go test` 指定工具链。构建产物使用纯 Go SQLite，部署时无需另装数据库服务。

## 持续集成

每次创建或更新 PR、推送到 main，或在 GitHub Actions 手动触发 [CI](../.github/workflows/verify.yml) 时，GitHub 托管的 Ubuntu Runner 会执行一个 `verify` 作业，限时 15 分钟。同一 PR 的新运行会取消旧运行。工作流只有仓库内容读取权限，无需云凭据，不会申请实例或发布产物。

作业检查 Git 历史中的凭据、Go 格式、Shell 脚本、工作流、模块一致性和静态分析结果。全量测试包含文档检查和控制器集成测试，启用竞态检测，按跨包统计的 Go 语句总覆盖率执行 75% 门槛。最后运行离线演练和 govulncheck。工具下载和漏洞库查询需要联网。

本地可用以下命令复现测试和覆盖率统计。将 Go 加入 PATH 后，在仓库根目录执行。

```sh
profile=$(mktemp)
go test -race -count=1 -coverpkg=spot-ci-runner/... -coverprofile="$profile" ./...
go tool cover -func="$profile"
rm -f "$profile"
make demo
```

## 从问题定位到代码

| 变更范围 | 入口 | 重点核对 |
| --- | --- | --- |
| 子命令、服务退出、云客户端装配 | [命令入口](../cmd/spot-ci/main.go) | 副作用、配置读取、监听错误与多池退出 |
| 配置、持久化结构 | [解析校验](../internal/config/config.go) · [共享类型](../internal/model/model.go) | 默认值、严格字段检查、旧租约反序列化 |
| 任务统计、领取和注册 | [监听](../internal/gh/listener.go) · [鉴权和 JIT](../internal/gh/client.go) | 断线、事件重放、注销时核对集合 |
| 排序、回退、回收 | [接口和排序](../internal/scheduler/cloud.go) · [控制器](../internal/scheduler/controller.go) | 容量、幂等、失败时停止复用 |
| 适配云 API | [CVM](../internal/cvm/instances.go) · [ECS](../internal/ecs/instances.go) | 过滤、出价、分页、错误分类 |
| 来宾机协议 | [Executor](../internal/tat/client.go) · [控制脚本](../guest/control) | 加密交付、回执、启动歧义、清理 |
| 恢复和演练 | [SQLite](../internal/store/store.go) · [模拟云](../internal/sim/sim.go) · [离线演练](../cmd/spot-ci/demo.go) | 重启前后租约一致，演练结束无剩余机器 |

## 增加一个云后端

1. 实现 `Cloud` 的 `Offers`、`Create`、`List`、`Terminate`。保留可以原样重放的候选快照。支持并发读取、上下文取消和分页。报价失败时可同时返回有效结果和错误。
2. 继承[租约协议](architecture.md)，创建时原子提交所有者、池、租约和过期时间标签。用同一租约标识做幂等键。只有明确无库存才包装 `model.ErrCapacity`，明确未成交的其他拒绝包装 `model.ErrRejected`。无法确认的结果保留为普通错误。
3. 让云助手实现 `Executor.Execute`，只在确认目标机器的命令退出码为零后返回解码内容。复用 `tat.NewWithExecutor` 处理 JIT 加密。不得将命令、凭据或响应正文放入错误和日志。
4. 在配置校验和 `connect` 注册后端。补充 SDK 模拟测试、示例配置、授权和费用说明。加入[调度回归测试](../internal/scheduler/controller_test.go)，覆盖超时后找回机器、重复事件、部分地域不可用、标签错配及释放重试。

## 测试和交付

```sh
go test -race -count=5 ./internal/scheduler
go test -cover ./...
go mod verify
make package
(cd dist && shasum -a 256 -c SHA256SUMS)
```

显式 `go` 命令需要 Go 在 PATH 中。`make linux` 只构建 Linux amd64 和 arm64 裸二进制及校验和。`make package` 还生成两个含运维文档的压缩包。部署包采用文件白名单，禁止加入真实环境文件、私钥和数据库。发布前检查包内可执行位和架构，并在对应 Linux 主机上做[单仓库验收](quickstart.md)。本地单测不覆盖真实库存、权限、系统服务及云端账单。

## 修改文档时

- 配置改动同步更新[字段参考](configuration.md)、示例和[配置测试](../internal/config/config_test.go)。命令改动同步更新帮助、操作指南及副作用说明。
- 状态、日志或表结构改动同步更新[架构](architecture.md)、[排障](troubleshooting.md)和[运维查询](operations.md)。镜像协议改动同步更新 guest 文档及脚本测试。
- [文档测试](check_test.go)检查本地相对链接、图片引用、代码围栏、Shell 语法、GitHub 认证片段及只读 SQL 示例。不会执行部署命令或请求外部网站。
- 面向使用者的页面从首页链接并加入 Makefile 的部署白名单，使用相对路径。仅源码使用的链接放在首页最后的“开发”一节和本页，打包时会排除。新增指南后在源码和打包目录都运行检查。

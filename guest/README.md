[首页](../README.md) / 执行机镜像

# Runner 镜像准备

## 适用范围

- Ubuntu 22.04 或更新版本，使用 systemd、GNU 用户工具和与实例架构匹配的官方 GitHub Actions runner。腾讯云实例应预装并启动 TAT Agent。使用阿里云执行器时，实例应预装并启动 Cloud Assistant Agent。
- 默认每台实例同时处理一个 GitHub Actions 作业。显式使用可信四槽模式时，同一池中的私有仓库、工作流、依赖和缓存写入者须处于同一信任域。
- 实例需要可访问云助手服务及 GitHub Actions 所需的 HTTPS 域名。构建工具及工作流所需的网络由镜像维护者配置。

## 安装

在干净的制镜实例上，从 [官方发布页](https://github.com/actions/runner/releases) 选择与 CPU 架构一致的 Linux Runner，下载压缩包并记录该版本的 SHA-256。将本项目的 guest 目录复制过去，在其上级目录运行以下命令。脚本会校验哈希，安装依赖、用户、工作目录和 systemd 服务，并执行一次本地就绪检查。它遇到已有的 seed 或同名账号时会停止。

```bash
sudo ./guest/install.sh "$RUNNER_TARBALL" "$RUNNER_SHA256"
```

安装前已装好依赖时可使用 `--skip-dependencies`。在已预置 Docker、语言工具、PG18 和 wheelhouse 的可信镜像上，执行以下安装及检查命令。

```bash
sudo ./guest/install.sh --trusted-four-slot --skip-dependencies "$RUNNER_TARBALL" "$RUNNER_SHA256"
sudo /usr/local/libexec/spot-ci-runner/control capacity
sudo /usr/local/libexec/spot-ci-runner/control ready
```

可信安装模式的 `capacity` 返回 4。安装只部署 guest 和 seed，工具准备完成后以 `ready` 验收。该检查要求四个槽全部空闲、cloud-init 完成、Chrome 和语言工具就绪、工具缓存标记和 Python wheel 文件存在、PG18 可执行文件和 PGMQ 1.13.2 摘要匹配。还会检查四个系统账号可访问 Docker 25 或更新版本、本地 ClickHouse 26.8 镜像存在，以及 github.com 的 DNS 和 HTTPS 正常。

可信四槽模式保留 `NoNewPrivileges=yes`，关闭 `RestrictSUIDSGID`。在 Ubuntu 26.04 上，开启后 GNU tar 解压 GitHub Action 时会返回 `Function not implemented`。仅将可信作业分配到这种有 Docker 权限的执行机。启动钩子安装为 `job-started.sh`，以便 GitHub Runner 识别。就绪检查允许 cloud-init 已完成、无错误且仅有弃用提示的情况，仍拒绝其他降级状态。

使用第一版腾讯云四槽镜像时，可在对应池显式设置 `legacy_four_slot: true`。控制器在就绪检查时核对原版脚本和 unit 摘要，利用 TAT 在 `/run` 中安装临时钩子和 systemd 配置，并在内存中运行新版就绪检查。实例重启会清除临时文件。新制镜像请直接使用新版安装脚本，并省略此选项。

准备镜像时使用从官方压缩包解出的全新 seed 目录。保持 seed、控制脚本、systemd unit 及其父目录由 root 管理，并限制普通用户的写入权限。镜像应处于 `ready` 状态，缓存为空，且没有预先注册的 runner、本地凭据或密钥。定期更新镜像中的 runner 版本和系统软件。

## 状态与清理

- `Ready` 检查空闲槽、依赖和 systemd 模板。腾讯云执行器还会通过 TAT API 确认目标实例的 Linux Agent 在线。
- 可信四槽的 `prepare <Runner名>` 自动预留序号最小的空槽，`start`、`status` 和 `clean` 通过相同的 Runner 名查找。预留与查找有锁保护。每个槽使用独立的服务 `spot-ci-runner@1.service` 到 `spot-ci-runner@4.service`、系统账号和运行态。单个槽的清理完成后可以单独复用。
- `Start` 通过云助手领取访客机生成的一次性 age X25519 公钥，然后提交加密的 JIT 配置。命令记录中的配置是密文，收据仅包含公钥或固定状态。解密后立即删除私钥，JIT 源文件在 systemd 接收后删除。两者均位于 root 控制的 `/run`。服务通过 systemd credentials 接收配置，并在启动时将其交给 listener。控制器支持至多 8192 字节的 JIT 配置。
- `running` 表示 listener 进程已启动，作业开始钩子尚未写入标记。会话注册结果以 GitHub 侧状态为准。`busy` 表示进程在运行且 `ACTIONS_RUNNER_HOOK_JOB_STARTED` 已记录作业开始。标记保留到清理，覆盖作业结束后的收尾阶段。`exited` 表示 listener 以状态码 0 退出。`failed` 表示进程不存在或异常结束。状态由访客机保存，控制器重启后可查询。实例重启会终止本次 runner。[`ACTIONS_RUNNER_HOOK_JOB_STARTED` 文档](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/run-scripts)
- `Clean` 等待 systemd 停止整组进程、核实 runner 账户没有残留进程，然后删除作业目录和运行时状态。作业目录内包含 runner 副本、工作区、诊断文件和独立的 `HOME`。默认保留 `/var/cache/spot-ci-runner`，可通过 `XDG_CACHE_HOME` 使用。缓存只能保存允许跨作业共享的数据。
- `Start` 或 `Clean` 报错后，该实例不再进入复用池。启动结果不明时，控制器先检查进程状态，等已开跑的任务退出或租约到期再销毁。JIT 注册状态由 GitHub 及控制器管理，guest 清理只处理本地状态。

## 权限与限制

- 云助手控制命令需要 guest root 来操作 systemd、隔离目录和凭据。腾讯云身份需要 `tat:DescribeAutomationAgentStatus`、`tat:RunCommand` 和 `tat:DescribeInvocationTasks`，通过 CAM 给这些操作授权，并将执行权限限制在 runner 实例。云助手以及 guest root 属于可信控制面。控制路径无需 SSH。 [腾讯云 TAT 访问管理](https://cloud.tencent.com/document/product/1340/56294)
- systemd 以专用 `spot-ci-runner` 用户运行 listener。该账户应只属于同名组，并且不授予 sudo、容器守护进程套接字、交互式登录或其他宿主机服务的权限。运行中的作业可写自己的目录、专用缓存和私有临时目录。需要特权容器、主机挂载或系统软件安装的工作流需使用相应预配镜像和隔离方案。
- 可信四槽的作业位置为 `/var/lib/spot-ci-runner/jobs/<槽号>`。每次预留都从只读工具种子复制出可写的 `RUNNER_TOOL_CACHE`，用同一目录设置 `AGENT_TOOLSDIRECTORY`。HOME、工作区、工具缓存、Cargo、Go 缓存和临时目录随槽清理，`ADMIN_WEB_TEST_PORT` 对应 18643–18646。
- 可信四槽的专用账号通过 `docker` 组使用宿主 Docker。宿主和作业共享 `/tmp`，便于 Docker 绑定挂载。Docker 套接字具备宿主机管理权限，仅适用于同信任域内的私有工作流。工作流负责清理自身创建的容器、卷、网络和共享临时目录中的文件。
- GitHub listener 会在运行目录中保存其短期运行配置，并提供自己的本地诊断文件。作业与 listener 使用同一账户，实例的内存、运行目录、缓存及主机服务的访问应按信任域控制。清理后仍可能存在磁盘残留和额外的主机状态。

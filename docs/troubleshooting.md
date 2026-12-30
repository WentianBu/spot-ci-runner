[首页](../README.md) / 故障排查

# 按症状排查

先判断是否仍在计费。**实例异常增加或控制器失联时**，先按[运维手册](operations.md)核对云端资源，再处理任务队列。下表中的英文短语可直接在控制器日志中搜索。涉及凭据时只核对变量名、授权范围和有效期。

## 服务启动失败

| 现象或日志 | 检查顺序 |
| --- | --- |
| `check` 失败 | 核对实际读取的文件路径和报错行。只允许单个 YAML 文档，池名忽略大小写判重。检查 [字段和时间单位](configuration.md) |
| `set TENCENTCLOUD_SECRET_ID` 或 `set ALIBABA_CLOUD_ACCESS_KEY_ID` | 检查服务的 EnvironmentFile 和未注释变量。程序不会加载当前目录的 env 文件。混合配置需要为两家云都提供凭据 |
| `acquiring single-controller lock` | 核实是否同时启动了前台进程和服务，或另一个服务正在使用同一数据库。只保留原控制器，勿删除锁文件 |
| `still has leases for another provider, owner or GitHub target` | 恢复原身份和配置，排空后再更换。单独更换云密钥指向另一个账号不一定触发此保护 |
| 数据库打不开或只读 | 检查工作目录、父目录写权限和磁盘空间。systemd 模板使用动态用户，数据库应位于服务状态目录 |

## 工作流一直排队

按“GitHub 需求 → 可购资源 → 云上启动 → Runner 接单”逐段排查。

| 现象或日志 | 下一步 |
| --- | --- |
| 服务 active 但没有购买日志 | 检查工作流 `runs-on`、目标仓库、现有 Scale Set 标签和 Runner Group 访问策略。检查是否达到池上限，特别是 `buying`、`deleting` 和未入库实例 |
| `GitHub initialization failed` | 约 30 秒后重试。确认 PAT 或 App 的目标范围、安装 ID、组名、私钥路径和服务读取权限。[鉴权说明](../internal/gh/README.md) |
| `GitHub scale set disconnected` | 确认没有其他监听者，检查控制器的出站连接和令牌。断线暂停新购和派发。若外部删除了集合，先确认旧作业，再重启服务 |
| `partial quote failure`、`pricing incomplete` | 查看失败地域和 API。检查镜像架构、盘类别和容量、可用区与子网的对应关系、账号权限。其余候选仍可能可用 |
| `no eligible offers`、`no eligible spot capacity` | 用 `plan` 区分全无报价和报价超限。核实竞价库存、机型白名单、结算币种。阿里云会跳过缺少计算明细的报价。不要盲目上调预算 |
| `plan` 有结果，但出现 `inventory unavailable` | 询价和列举实例是不同权限。腾讯云核对 DescribeInstances，阿里云核对 ListTagResources 和 DescribeInstances。控制器跳过无法盘点的地域 |
| `purchase` 后停留在 `buying` | 按日志中的租约标识在原地域查标签。购买结果不明时保留数据库，允许控制器以同一 ClientToken 重试。避免手动重复下单 |
| `guest not ready` | 查看实例是否 RUNNING、助手是否上线、镜像是否包含可执行脚本。只在**空闲且未分配**的制镜机上以 root 执行下方检查 |
| `JIT request failed`、`runner launch unconfirmed` | 核对 GitHub 权限、云助手回执、age、systemd 和 Runner 版本。JIT 最长 8192 字节。先查作业是否已经开始，不要重发配置 |
| `waiting` 超时或 `guest status` | 检查云主机的 DNS、时间、TLS、NAT、GitHub 出站和助手执行状态。云主机已开机并不保证 Runner 已注册 |

```sh
sudo /usr/local/libexec/spot-ci-runner/control ready
```

预期输出 `ready`。若失败，检查[镜像前置条件](../guest/README.md)。忙碌实例会拒绝就绪检查，不能据此判定镜像损坏。

## 任务已结束但机器仍在

| 现象或日志 | 解释和处理 |
| --- | --- |
| GitHub 已完成，机器还在 `busy` | 控制器等待 Runner 进程退出。检查云助手可用性，避免在进程仍运行时手动清理 |
| `cleanup failed` | 本次机器不会复用。核对用户残留进程、挂载、系统服务及工作目录。观察是否进入 `deleting` |
| `idle` 超过预期 | 检查是否设置最小保有量，空闲时间从进入 `idle` 开始。检查是否出现新需求及轮询延迟 |
| `terminate`、`orphan termination` | 核对实例 ID、账号、地域、释放权限及云端保护设置。成功提交后云平台仍需时间处理 |
| `untracked instance reserved until expiry` | 云标签匹配但本地没有租约。控制器将它隔离并占用容量。检查数据库路径与过期标签，标签缺失时需人工核实 |
| `runner removal pending` | GitHub 尚未确认注销。检查原 Scale Set 和凭据，机器可能已经释放，分开核实 |
| `sweep` 没有输出 | 检查退出码、时钟、配置中保留的地域和四个云标签。未到期机器不会列出。只读扫描不显示所有在用机器 |

需要协助时提供脱敏后的池名、地域、阶段、时间和具体错误，注明是 `check`、`plan`、`run` 还是 `sweep`。不要附完整环境、App 私钥、JIT、授权 URL 或云助手命令正文。

## Actions 显示作业排队，Scale Set 没有作业

监听器会记录每个批次的 `scale_set_id`、`listener_session` 和 `message_id`。在同一个批次中，`request_id` 和 `run_id` 可串联作业可领取、分配、开始、完成及取消等事件。领取日志包含请求和服务实际接受的 ID。GitHub 的部分接受是成功响应，监听器会确认批次。领取请求失败时会停止处理该批次，交由 GitHub 重投。确认失败后，同进程重新收到同一批次时会复用成功的领取结果。Actions REST 的 `actions_job_id` 与 Scale Set 的 `request_id` 是不同的标识，两侧可按 `run_id` 对照。

仓库级注册默认每 5 分钟检查本仓库排队作业。组织级注册可通过 [`github.queue_repositories`](configuration.md) 列出池服务的仓库。检查排队或运行中的工作流的最新尝试，仅匹配仍在排队、唯一标签等于池名、且已知 Runner Group 与池一致的作业。请在扫描范围内使用唯一的池标签。排队作业可能没有 Runner Group 字段，组织级检查依赖管理员正确配置仓库与池的对应关系。只有组选择器或包含多个标签的作业不在匹配范围。

同一个作业至少在连续 4 次完整检查中匹配，且连续观测至少 15 分钟，期间 Scale Set 的最新可领取、已领取、已分配和运行作业统计始终为零，才会触发恢复。控制器主动读取 Scale Set 统计后中断长轮询，在已开始的批次处理完毕后冻结新启动、关闭旧监听会话并重建；新会话有效时恢复。持续不一致的同一事件只尝试一次主动重建，后续仍不一致会记录告警。主动重建至少间隔一小时。Actions 队列只用于诊断，扩容仍依据 Scale Set 的已分配数。

出现 `GitHub queue cross-check unavailable` 时，检查凭据的 Actions 读取权限和仓库可见性。权限不足、限流、查询失败和扫描超过分页预算会中断连续判断。该检查只读取工作流及作业状态，控制器不会取消或重跑 CI。进程重启后，观测窗口、重建冷却时间和未确认批次的记录会重新开始。

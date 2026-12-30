[首页](../README.md) / 参考

# 配置与命令参考

只接受一个 YAML 文档。未知字段会报错。时间写成带单位的值，如 `15s`、`10m`、`1h30m`。文件中使用真实的资源 ID 和环境变量**名称**，程序不展开 `$VAR`。修改配置或凭据后需重启。

## 命令与副作用

除 `demo` 外，均可在子命令后使用 `-config 路径`，默认读取工作目录下的 `config.yaml`。用 `./spot-ci --help` 查看命令。

| 命令 | 需要的输入 | 会发生什么 |
| --- | --- | --- |
| `demo` | 无 | 临时目录内模拟两个任务，完成后删除临时库 |
| `check` | YAML | 本地解析并打印池摘要，不核实凭据、权限、路径可写性或资源是否存在 |
| `plan` | YAML、云凭据 | 实时只读询价，输出池名、名次、地域、可用区、机型和小时价。部分报价失败会告警，任一池无候选时退出码非零 |
| `run` | YAML、云和 GitHub 凭据、可写本地目录 | 创建或复用 Scale Set，维护 SQLite，按需求申请、控制和释放收费实例 |
| `sweep` | YAML、云凭据 | 只列出过期且匹配标签的实例，不读本地数据库或 GitHub |
| `sweep -apply` | 同上及释放权限 | 重新扫描并请求释放，可能中断在跑作业。没有单实例选择参数 |

`plan`、`run` 和 `sweep` 会先初始化文件中出现的所有云后端。少一个后端的凭据也会导致整条命令失败。单独排查某个池时可复制一份只含该池的配置用于只读检查。

## 顶层字段

| 字段 | 默认值或要求 | 含义 |
| --- | --- | --- |
| `owner` | 必填 | 部署标识，写入云标签。应在账号内唯一、稳定，与 GitHub 组织名无绑定关系 |
| `database` | `spot-ci.db` | 本地 SQLite 文件。相对路径按**进程工作目录**解析，父目录须已存在。禁止内存库、`file:`、`?` 和 `#` |
| `interval` | `15s` | 允许 1s 至 1m。收到需求事件还会提前唤醒调度 |
| `pools` | 至少一项 | 每项管理一个 Scale Set，每个池有独立的并发上限 |

`owner` 和池名均为 1 至 63 个字符，以英文字母或数字开头，其余可含英文字母、数字、下划线或连字符。池名在同一文件内忽略大小写判重。

## 每个池的字段

| 字段 | 默认值或要求 | 含义 |
| --- | --- | --- |
| `name` | 必填 | Scale Set 名、创建时的路由标签和租约分组键 |
| `provider` | `tencent` | 可选 `aliyun`。同一池不跨云切换 |
| `github.url` | 必填 | HTTPS 仓库或组织 URL，不带凭据、查询串或片段 |
| `github.group` | 默认 Runner Group | 组织共享时使用已授权的组名 |
| `github.queue_repositories` | 仓库级直接检查注册仓库 | 组织级填入池服务的 `owner/repository` 列表，例如 `[example/stock-data]`。企业级注册不支持队列检查。 |
| `github.token_env` | `GITHUB_TOKEN` | 存放 PAT 的环境变量名。App 模式省略此字段 |
| `github.app_id`、`github.installation_id`、`github.private_key_file` | App 模式三项齐全 | 两个正整数 ID 和控制器可读的 RSA PEM 路径，见[鉴权示例](../internal/gh/README.md) |
| `min_instances` | `0` | 最小机器总数，不能大于上限。正值会保持收费容量，不保证保留同等数量的空闲机器 |
| `max_instances` | 必填，1 至 2147483647 | 该池的实例上限 |
| `runners_per_instance` | `1` | 单机 Runner 上限。腾讯云且 `max_instances: 1` 时可设为 `4`，需要报告四槽容量的 guest 镜像。GitHub 监听容量为两项上限的乘积 |
| `legacy_four_slot` | `false` | 仅适用于腾讯云的第一版可信四槽镜像。通过 TAT 在启动时配置带扩展名的钩子并为可信服务关闭 `RestrictSUIDSGID`，参见[镜像说明](../guest/README.md) |
| `idle_timeout` | `0s` | 非负。零表示任务结束后销毁。示例中的 10m 才会开启复用。四槽模式填零时，首个 Runner 退出后停止派发，待其余槽位停止再释放实例 |
| `startup_timeout` | `5m` | 开机就绪和等待接单各自的超时，填零恢复默认 |
| `max_lifetime` | `3h` | 从申请开始计算，必须大于启动超时。填零恢复默认。四槽模式必须大于启动超时加 30 分钟。到期可中断作业，复用不会续期 |
| `instance_types` | 非空列表 | 机型白名单。填写顺序不决定优先级 |
| `pricing.market`、`pricing.strategy` | `spot`、`lowest_price` | 当前仅支持这组值 |
| `pricing.max_hourly_price` | 必填，有限正数 | 以云账号报价币种为单位的单台小时价上限。额外费用见[费用边界](security.md) |
| `system_disk.type`、`system_disk.size_gb` | 必填 | 云厂商的盘类型和正整数容量。应能容纳镜像、构建目录和缓存 |
| `bandwidth_mbps` | `0` | 非负整数。零需已有出站路径。正值时腾讯云默认按带宽小时计费，阿里云按公网流量计费 |
| `internet_billing` | 腾讯云默认 `bandwidth` | 仅限腾讯云。`traffic` 要求 `bandwidth_mbps` 为正值，分配公网 IP 并按流量计费。`plan` 单列每 GB 价格，流量费不计入 `max_hourly_price` |
| `regions` | 非空列表 | 每个地域一套网络、镜像和可用区设置 |

## 地域字段与凭据

每个 `regions` 元素都需要以下五项。资源须同地域且相互兼容，镜像架构和所有候选机型应匹配。

| 字段 | [腾讯云模板](../config.example.yaml) | [阿里云模板](../examples/aliyun.yaml) |
| --- | --- | --- |
| `name` | `ap-hongkong` | `ap-southeast-1` |
| `image_id` | 本地域 CVM 镜像 ID | 本地域 ECS 镜像 ID |
| `vpc_id` | 目标 VPC | 目标 VPC，实际创建通过 vSwitch 定位 |
| `security_group_id` | 安全组 ID | 安全组 ID |
| `subnets` | 例如 `ap-hongkong-2` 映射到子网 ID | 例如 `ap-southeast-1a` 映射到 vSwitch ID |

同一池内地域名不可重复。一个地域的多个可用区放在同一个 `subnets` 映射中。键使用完整可用区 ID，不能只写区号。

| 云 | 必需环境变量 | 使用临时凭据时另填 |
| --- | --- | --- |
| 腾讯云 | `TENCENTCLOUD_SECRET_ID`、`TENCENTCLOUD_SECRET_KEY` | `TENCENTCLOUD_SESSION_TOKEN` |
| 阿里云 | `ALIBABA_CLOUD_ACCESS_KEY_ID`、`ALIBABA_CLOUD_ACCESS_KEY_SECRET` | `ALIBABA_CLOUD_SECURITY_TOKEN` |

同一进程内每个云后端共享一套云凭据。GitHub 凭据按池设置。需要同一云的多个账号时，分别部署控制器，使用独立配置、数据库和 Scale Set。临时凭据不会自动续期。[环境文件模板](../deploy/controller.env.example) · [部署步骤](deployment.md)


### Actions 队列检查权限

队列检查复用池的 PAT 或 GitHub App 安装身份。细粒度 PAT 和 GitHub App 需要对检查范围内的仓库授予 **Actions: Read**，并确保目标仓库已选中或已安装该 App。经典 PAT 访问私有仓库需要 `repo` 权限。既有 Runner 注册和管理权限也需要保留。队列检查权限不足时，监听和扩容仍依赖原有 Scale Set 权限。详见 [GitHub 工作流运行 REST API](https://docs.github.com/en/rest/actions/workflow-runs)及[工作流作业 REST API](https://docs.github.com/en/rest/actions/workflow-jobs)。

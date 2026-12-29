[首页](../README.md) / 日常运维

# 运维手册

以下路径适用于[随附的 systemd 部署](deployment.md)。前台模式请使用实际工作目录和数据库路径。**切勿直接改写租约行、清空数据库或删除锁文件来解除容量限制。** 这样做可能让控制器失去机器和 Runner 之间的对应关系。

## 查看服务和租约

在控制器上检查最近 30 分钟的日志。用 `pool` 定位项目，用 `instance` 跟踪主机，用 `runner` 区分复用同一主机的两次任务。日志里的 `token` 是租约标识，对应云标签 `spot-ci-lease`。

```sh
systemctl status spot-ci.service --no-pager
sudo journalctl -u spot-ci.service --since '30 minutes ago' --no-pager
```

可选安装 SQLite 命令行工具，程序运行本身无需该工具。以下命令以只读方式打开默认数据库。

```sh
sudo sqlite3 -readonly -header -column /var/lib/spot-ci/spot-ci.db
```

查询当前租约。空实例 ID 可能表示购机结果待确认。`retired` 仍有记录通常表示 GitHub 注销待重试。时间字段来自控制器，含时区偏移。

```sql
SELECT pool, token,
       json_extract(data, '$.ID') AS instance,
       json_extract(data, '$.Phase') AS phase,
       json_extract(data, '$.Runner') AS runner,
       json_extract(data, '$.Offer.Region') AS region,
       json_extract(data, '$.Expires') AS expires
FROM leases ORDER BY pool, rowid;
```

查看最近的状态变化。`at` 为 UTC，`hourly` 是创建时的报价，不能直接当作实际账单。短任务可能未采集到 `busy`。查看完成后输入 `.quit`。

```sql
SELECT at, pool, instance, runner, phase, region, zone, machine, hourly
FROM history ORDER BY rowid DESC LIMIT 30;
```

## 控制器离线或疑似持续计费

1. 暂停相关工作流的新投递。查看云控制台中匹配 `spot-ci-owner` 和 `spot-ci-pool` 的全部实例，记录 ID、状态、租约标识和过期时间。若标签丢失，用历史记录中的实例 ID 补查。
2. 在独立清理机检查 `systemctl list-timers spot-ci-sweep.timer` 和 `sudo journalctl -u spot-ci-sweep.service -n 50 --no-pager`。按下方命令只读扫描。没有输出只说明没有找到符合条件的到期实例，未到期、缺失标签、配置遗漏或不可见的资源仍可能计费。
3. 未到期且有作业的机器优先恢复原控制器。已经到期的机器核实后可启动清理服务。它会重新扫描并释放**全部匹配项**，包括仍在运行的作业。仅处理单台时，在云控制台按核实过的实例 ID 操作。
4. 查看清理服务退出结果，在云控制台确认释放完成，复查独立磁盘、公网地址和其他计费项。若控制器仍有需求或最小保有量，它可能再次扩容。

只读扫描使用清理机本地的身份和配置。

```sh
sudo systemd-run --wait --pipe --collect \
  --property=EnvironmentFile=/etc/spot-ci/sweep.env \
  /usr/local/bin/spot-ci sweep -config /etc/spot-ci/config.yaml
```

确认接受释放范围和中断风险后，才手动执行以下操作。

```sh
sudo systemctl start spot-ci-sweep.service
sudo journalctl -u spot-ci-sweep.service -n 30 --no-pager
```

日志中的 `apply=true` 表示请求执行释放，不代表逐台释放已成功。若两台主机同时不可用，需直接从云控制台核实账单和资源。

## 排空、迁移和停用

以一个池为单位执行。改名、换仓库、换云账号、删除地域、替换镜像或迁移数据库时，先保留旧的池定义和回收范围。

1. 暂停目标工作流，等待排队和执行中的任务结束。需要保留其他仓库时只暂停有关项目。
2. 将原池的 `min_instances` 和 `idle_timeout` 设为零，保留原 `name`、`owner`、账号、地域和 GitHub 范围。`max_instances` 必须保持正值。先执行 `/usr/local/bin/spot-ci check -config /etc/spot-ci/config.yaml`，再执行 `sudo systemctl restart spot-ci.service`。配置重启会重连该进程内的所有池。
3. 等待该池租约退出，并在云控制台确认无剩余实例。未接单的 Runner 可能需要等待启动超时。若卡在注销，先恢复原 GitHub 授权。
4. 确认排空后再修改或移除配置。迁移时先停止旧进程，再启动新进程。新地域投入使用前先更新清理机配置。最后恢复投递并做一次[手动验收](quickstart.md)。
5. 停用最后一个池时，无需提交空的 `pools`。排空后执行 `sudo systemctl disable --now spot-ci.service`。再次确认计费资源清零后，在清理机停用 `spot-ci-sweep.timer`，按需移除 GitHub Scale Set、镜像和快照，最后撤销凭据。

## 备份、升级和回滚

- **备份**。保留旧二进制、配置、服务文件和对应版本的凭据引用。使用 [SQLite 在线备份](https://sqlite.org/cli.html)得到一致副本，备份目录仅管理员可读。历史表不会自动清理，监控数据库大小和磁盘空间。
- **升级**。先用新二进制执行离线演练、检查现有 YAML，核对数据库和镜像兼容性。在维护窗口停止旧服务，原位安装新二进制，服务文件变化时执行 `daemon-reload`，然后启动服务并核实原租约。同步升级独立清理机。新建 Scale Set 禁用 Runner 自动更新，镜像中的 Runner 需要独立维护。
- **回滚**。停止新进程，先核对升级后是否发生购机、启动或释放。优先使用兼容的当前数据库回退二进制。旧备份可能缺少新租约或包含已过期的购买意图。恢复备份前先暂停投递、核对云端和 GitHub 实况，保留故障现场，确保没有另一个写入者。恢复到服务目录的数据库需允许动态服务用户读写。
- **凭据轮换**。先确认新身份能查看全部原有租约资源并执行相同操作，再替换环境文件或 App 私钥并重启。清理机的环境文件在每次任务启动时重新读取。最后撤销旧凭据。

以下示例在控制器生成并检查备份。目录使用唯一名称，避免覆盖上一次备份。

```sh
set -e
backup_dir=$(sudo mktemp -d /var/backups/spot-ci.XXXXXXXX)
sudo sqlite3 -readonly /var/lib/spot-ci/spot-ci.db ".backup '$backup_dir/state.db'"
sudo sqlite3 -readonly "$backup_dir/state.db" 'PRAGMA quick_check'
```

应返回 `ok`。如主机没有 `/var/backups`，先创建受限备份目录或选用其他已有目录。

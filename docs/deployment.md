[首页](../README.md) / Linux 部署

# 部署控制器与独立清理机

在 PVE 的 Linux 虚拟机或普通 Linux 主机上运行控制器。以下假定主机有 systemd、系统 CA 证书、准确的系统时间和可用的 HTTPS 出站网络。在[首次运行](quickstart.md)准备好的目录执行。两台主机分别使用与各自架构匹配的二进制。

| 位置 | 安装内容 | 需要的权限 |
| --- | --- | --- |
| 控制器 | `spot-ci.service`、配置、凭据、本地持久盘 | GitHub Runner 管理，云询价、购买、查询、远程执行和释放 |
| 独立清理机 | `spot-ci-sweep.timer`、对应服务、相同池配置、单独的云凭据 | 发现和释放受管实例。无需 GitHub 凭据、私钥、SQLite 或远程执行权限 |
| 云上执行机镜像 | [guest 脚本与 Runner](../guest/README.md) | 无控制器密钥。通过云助手接收命令 |

清理机应能在家庭服务器断电时继续运行。只在同一台主机上配置定时器可以应对控制器进程退出，无法覆盖整机停机。云标签本身不会主动释放实例。

## 两台主机分别安装公共文件

确认已替换模板中的资源 ID。配置只包含变量名和私钥路径，真实凭据单独保存。以下步骤用于全新安装，已有部署先按[运维手册](operations.md)备份。

```sh
./spot-ci check -config config.yaml
sudo install -m 0755 spot-ci /usr/local/bin/spot-ci
sudo install -d -m 0755 /etc/spot-ci
sudo install -m 0644 config.yaml /etc/spot-ci/config.yaml
```

## 先在清理机配置定时器

单独创建 `sweep.env`，只填写[云环境变量](configuration.md)，对应账号和地域须覆盖所有受管池。不要将控制器的环境文件或 App 私钥复制到清理机。先只读核对范围。

```sh
sudo install -m 0600 sweep.env /etc/spot-ci/sweep.env
sudo systemd-run --wait --pipe --collect \
  --property=EnvironmentFile=/etc/spot-ci/sweep.env \
  /usr/local/bin/spot-ci sweep -config /etc/spot-ci/config.yaml
```

正常情况下，新部署没有过期实例，命令成功且不列出实例。若出现意外实例 ID，先检查云账号、`owner` 和池名是否撞名。只读扫描成功无法证明身份有释放权限。

**启用后会真正释放到期机器，包括仍在运行作业的机器。** [定时器](../deploy/spot-ci-sweep.timer)每五分钟触发一次，带随机延迟，补跑错过的时段。[清理服务](../deploy/spot-ci-sweep.service)启动时直接传入 `-apply`。

```sh
sudo install -m 0644 deploy/spot-ci-sweep.service deploy/spot-ci-sweep.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now spot-ci-sweep.timer
systemctl list-timers spot-ci-sweep.timer
sudo journalctl -u spot-ci-sweep.service -n 30 --no-pager
```

检查下一次执行时间。第一次执行后应有成功退出记录，服务执行完返回 inactive 属正常现象。可用 `systemctl show spot-ci-sweep.service -p Result` 查看结果。每次修改地域和池时同步更新清理机，旧范围内仍有实例时保留原配置覆盖。

## 再在控制器配置常驻服务

将[环境模板](../deploy/controller.env.example)中的所需变量填入 `controller.env`。每行 `KEY=value`，不要加 `export`。避免把云密钥或 PAT 放进命令行。

```sh
sudo install -m 0600 controller.env /etc/spot-ci/controller.env
sudo install -m 0644 deploy/spot-ci.service /etc/systemd/system/
```

[服务模板](../deploy/spot-ci.service)使用动态用户，工作目录是 `/var/lib/spot-ci`。保留默认相对路径 `database: spot-ci.db`，实际数据库即 `/var/lib/spot-ci/spot-ci.db`。前台命令默认在启动目录创建数据库。已有前台租约时先排空再切换，避免两个进程分别管理同一批实例。

### 仅 GitHub App 模式需要的私钥

使用 PAT 可跳过此节。以下示例将本地 `github.pem` 交给 systemd 读取，服务内使用只读凭据文件。控制器与清理机的 YAML 都使用 `private_key_file: /run/credentials/spot-ci.service/github.pem`，只有控制器需要实际文件。

```sh
sudo install -m 0600 github.pem /etc/spot-ci/github.pem
sudo install -d -m 0755 /etc/systemd/system/spot-ci.service.d
printf '%s\n' '[Service]' 'LoadCredential=github.pem:/etc/spot-ci/github.pem' \
  | sudo tee /etc/systemd/system/spot-ci.service.d/github.conf >/dev/null
```

多个 App 需要为各自的私钥分配独立的文件名和加载项。详见 [systemd 凭据机制](https://www.freedesktop.org/software/systemd/man/latest/systemd.exec.html)。

## 启动与验收

确认没有其他进程监听同一 Scale Set。启动后即可能申请收费实例，特别是 `min_instances` 大于零或已有待处理任务时。

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now spot-ci.service
systemctl is-active spot-ci.service
sudo journalctl -u spot-ci.service -n 50 --no-pager
```

服务启动前自动执行 `check`。进程为 active 时，某个池仍可能正在重试 GitHub 认证。按[首次运行的验收步骤](quickstart.md)验证每个池，排查时查看[日志关键词](troubleshooting.md)。停止服务不会自动释放机器。

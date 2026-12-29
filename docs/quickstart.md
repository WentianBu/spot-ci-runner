[首页](../README.md) / 首次运行

# 从离线演练到第一个真实作业

目标是先让一个私有仓库完成两次手动 CI，再确认机器已经释放。整个流程只需要一台控制器主机和一个云账号。下文以腾讯云、池名 `rust-ci` 为例，阿里云示例的池名是 `build-ecs`。

## 1. 检查控制器

Linux 选与控制器架构对应的包。Intel 和 AMD 的 x86-64 主机用 amd64，AArch64 用 arm64。解压到空目录，进入包含 `spot-ci` 的目录。源码用户先执行 `make build`。

```sh
./spot-ci demo
./spot-ci check -config config.example.yaml
```

预期演练最后显示 `OK · 2 jobs, 1 VM, 2 JIT registrations, 2 cleanups, 0 VMs remaining`。它使用临时 SQLite 和模拟时钟。第二条命令会显示 `rust-ci`、`tencent`、仓库 URL 和上限，即使资源 ID 是占位符也能通过。

## 2. 准备云端资源

**从制镜起就可能产生费用。** 先读[安全与费用检查](security.md)。控制器和执行作业的云主机是两种角色，安装位置不同。

1. 选一个地域和一个可用区，准备 VPC、具备出站能力的子网以及安全组。默认 `bandwidth_mbps: 0` 需要 NAT 等已有出口。确保云助手可用，且云主机能通过 HTTPS 访问 [GitHub Actions 所需域名](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)和工作流的依赖源。
2. 在干净的 Ubuntu 制镜实例上安装对应云助手、项目工具链和 [Runner 脚本](../guest/README.md)。确认本地检查输出 `ready` 后再制作镜像。清点并释放不再需要的临时制镜资源。控制器无需安装 Runner。
3. 给控制器配置受限云身份，按 [CVM 与 TAT](../internal/cvm/README.md) 或 [ECS 与云助手](../internal/ecs/README.md) 对照 API 清单。准备 [GitHub 凭据](../internal/gh/README.md)，只授权本次试用的仓库。

## 3. 填写配置并只读询价

以下复制命令适用于尚无本地配置的工作目录。使用阿里云时把第一条命令的源文件换成 [examples/aliyun.yaml](../examples/aliyun.yaml)。

```sh
cp -n config.example.yaml config.yaml
umask 077
cp -n deploy/controller.env.example controller.env
```

- 编辑 `config.yaml`，设置唯一的 `owner` 和真实的 `github.url`。仅保留已准备好的地域，替换镜像、VPC、安全组、可用区和子网 ID。选择实际机型、系统盘和可接受的小时价格。字段见[配置参考](configuration.md)。
- 首次设 `min_instances: 0`、`max_instances: 1`、`idle_timeout: 10m`，只允许可信工作流。用 `idle_timeout: 0s` 可以禁用跨作业复用，验收时应看到不同实例。
- 编辑 `controller.env`，填写对应云凭据及 `github.token_env` 指定的 PAT。腾讯云示例使用 `GITHUB_TOKEN`，阿里云示例使用 `PROJECT_B_PAT`，后者需取消模板中的注释。使用 GitHub App 时改用私钥配置。程序不会自动读取 env 文件。

```sh
./spot-ci check -config config.yaml
```

若已通过密钥管理工具将云凭据注入当前终端，直接执行 `./spot-ci plan -config config.yaml`。否则可在 Linux 控制器上让 [systemd-run](https://www.freedesktop.org/software/systemd/man/latest/systemd-run.html) 为临时进程加载环境文件。以下命令只询价，不会启动常驻服务。

```sh
sudo systemd-run --wait --pipe --collect \
  --property="EnvironmentFile=$PWD/controller.env" \
  "$PWD/spot-ci" plan -config "$PWD/config.yaml"
```

期望每个池至少有一个候选，第一行是最低有效报价。没有候选时先[排查询价](troubleshooting.md)。`plan` 不验证 GitHub、助手是否在线、实际购买权限或释放权限。

## 4. 运行并验收

完成[独立回收和常驻部署](deployment.md)，只启动一个控制器。若仅前台试跑，先在当前终端注入全部凭据，执行 `./spot-ci run -config config.yaml`。不要同时启动前台进程和服务，也不要在仍有租约时切换数据库路径。

将[测试工作流](../examples/workflow.yaml)放入目标仓库默认分支的 `.github/workflows/spot-ci-smoke.yaml`，把 `runs-on` 设为池名。在 GitHub 的 Actions 页[手动触发](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/manually-run-a-workflow)一次。等日志出现 `to=idle` 且前一个作业已经完成，再在空闲窗口内触发第二次。

| 检查点 | 通过条件 |
| --- | --- |
| 首次扩容 | 日志出现 `buying`、`booting` 和实例 ID，GitHub 作业打印非 root 身份及 Runner 名 |
| 第二次执行 | 允许复用且清理成功时，实例 ID 相同，两个 Runner 名不同。短作业可能来不及记录 `busy` |
| 空闲回收 | 日志依次出现 `deleting` 和 `retired`，云控制台确认实例已释放。再检查磁盘、公网 IP、快照等独立资源 |
| 异常退出 | 在云控制台按部署标签盘点，按[运维手册](operations.md)处理。不要把停止服务当作验收通过 |

全部通过后再增加地域、并发或[第二个仓库](../internal/gh/README.md)。建议同时记录从触发到接单的时间和首笔实际费用。

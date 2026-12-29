<img src="assets/icon.svg" width="88" height="88" alt="spot-ci-runner">

# spot-ci-runner

[![CI](https://github.com/WentianBu/spot-ci-runner/actions/workflows/verify.yml/badge.svg?branch=main)](https://github.com/WentianBu/spot-ci-runner/actions/workflows/verify.yml)

给可信的私有仓库按需启动 GitHub Actions Runner。在家庭服务器或 PVE 虚拟机上运行一个 Go 程序，用 YAML 配置资源池，用本地 SQLite 保存租约。控制器通过出站连接监听 GitHub 并管理云主机，无需前置 Job、Webhook、入站 SSH 或 Kubernetes。

每个池选择腾讯云 CVM 或阿里云 ECS，在同一云内跨地域询价、择低购买、缺货换型。可以让多个仓库各用自己的池，也可以给互相信任的仓库共享组织级池。**实例可复用，Runner 每个任务重新注册。**

## 先用一分钟离线体验

在已解压的 Linux 部署包目录运行以下命令。从源码开始请先执行 `make build`，需要 Go 1.27.3 或以上。

```sh
./spot-ci demo
./spot-ci check -config config.example.yaml
```

演练模拟香港缺货后切换到新加坡，两个作业先后使用一台机器，最终释放。看到 `0 VMs remaining` 即通过。两条命令都不需要账号。**已完成离线和模拟接口测试，尚未验证真实云环境、GitHub 调度、冷启动时间或实际费用。**

## 文档导航

| 你要做的事 | 从这里开始 |
| --- | --- |
| 第一次在云上跑 CI | [单仓库上手和验收](docs/quickstart.md) · [手动测试工作流](examples/workflow.yaml) |
| 配置池、预算、地域和时间限制 | [配置与命令参考](docs/configuration.md) · [腾讯云示例](config.example.yaml) · [阿里云示例](examples/aliyun.yaml) |
| 接入多个 GitHub 项目 | [仓库隔离、组织共享与鉴权](internal/gh/README.md) · [三池配置](examples/multi-repo.yaml) |
| 制作镜像、授予云权限 | [镜像安装](guest/README.md) · [腾讯云 CVM 与 TAT](internal/cvm/README.md) · [阿里云 ECS 与云助手](internal/ecs/README.md) |
| 部署到 Linux 或 PVE | [控制器和独立回收定时器](docs/deployment.md) · [凭据模板](deploy/controller.env.example) |
| 评估权限、复用风险和费用 | [上线安全检查](docs/security.md) |
| 查日志、备份、升级、停用 | [运维手册](docs/operations.md) |
| 任务排队、重复开机、机器未释放 | [按症状排查](docs/troubleshooting.md) |
| 理解调度、重试和恢复 | [架构与状态机](docs/architecture.md) |

首次试用建议只启用一个池，设 `min_instances: 0`、`max_instances: 1`。**启动控制器可能产生费用。停止控制器不会释放现有实例。** 提前安排独立回收，并给长任务留足租约时间。

## 开发

[开发与文档维护指南](docs/development.md) 包含源码地图、测试、扩展云后端和打包步骤。当前版本需要自行准备并同步镜像，不包含 Packer。

[首页](../../README.md) / GitHub

# 让多个 GitHub 项目使用 Runner

一个池对应一个 GitHub Actions Scale Set。先确定哪些仓库可以使用同一台机器和缓存，再选择注册范围。即使多个池使用同一镜像和子网，它们也不会互相接管实例。

## 选择仓库范围

[完整三池示例](../../examples/multi-repo.yaml)展示两种模式。它用 YAML 锚点复用机型、网络和镜像配置，第二个和第三个池各自覆盖整个 `github` 字段。

| 池 | GitHub 注册范围 | 工作流路由 | 容量和复用 |
| --- | --- | --- | --- |
| `project-a` | 仓库 `example/project-a` | `runs-on: project-a` | 最多 2 台，空闲 10 分钟 |
| `project-b` | 仓库 `example/project-b` | `runs-on: project-b` | 最多 1 台，任务后释放 |
| `trusted-team` | 组织 `example` 的 `trusted-repositories` 组 | `runs-on: trusted-team` | 获准仓库共享最多 2 台，空闲 10 分钟 |

**独立池**适合权限、依赖或并发目标不同的仓库。复制一个池，修改 `name`、`github.url`、凭据和并发上限，别忘了同步修改工作流标签。可用以下命令离线检查解析结果。

```sh
./spot-ci check -config examples/multi-repo.yaml
```

**组织共享池**适合互相信任、愿意共享额度和缓存的仓库。在 GitHub 组织的 Runner Groups 中创建组，选择只允许指定仓库访问。将组织 URL 和组名填入池配置。未填 `group` 时使用默认组。路由标签用于匹配任务，仓库授权由 [GitHub Runner Group](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/manage-access) 控制。共享池不提供按仓库预留名额或缓存隔离。

同一进程可混合腾讯云和阿里云池。把[阿里云模板](../../examples/aliyun.yaml)的池对象追加到同一个 `pools` 列表，沿用顶层 `owner`。不要直接拼接两份完整 YAML。跨云时显式指定机型、盘、地域和网络，避免继承另一家云的资源 ID。

## 选择一种认证方式

**PAT** 适合首次接入。片段放在池的 `github` 字段下，实际令牌由控制器环境提供。

```yaml
github:
  url: https://github.com/example/project-a
  token_env: PROJECT_A_PAT
```

默认变量名为 `GITHUB_TOKEN`，这里指控制器持有的管理员令牌，与作业内置令牌分开。细粒度 PAT 在目标范围授权，仓库级需要 Administration 读写，组织级需要 Self-hosted runners 读写。若使用经典 PAT，GitHub 给出的对应范围是 `repo` 和 `admin:org`。优先选择权限范围更小的方式。参见 [GitHub 认证权限说明](https://docs.github.com/en/actions/how-tos/manage-runners/use-actions-runner-controller/authenticate-to-the-api)。

**GitHub App** 适合长期部署。创建 App 后安装到目标组织或仓库，授予上述相应读写权限。记录数字 App ID 和 Installation ID，下载 RSA 私钥。以下片段使用 [systemd 凭据挂载](../../docs/deployment.md)。

```yaml
github:
  url: https://github.com/example
  group: trusted-repositories
  app_id: 123456
  installation_id: 98765432
  private_key_file: /run/credentials/spot-ci.service/github.pem
```

使用数字 App ID，控制器将其转为 JWT 签发者字符串。不要同时设置 `token_env`。检查安装范围、组织审批及私钥读取权限。轮换后重启服务。

## 路由和验证

1. 首次启动时控制器按组和池名查询，缺失时创建同名 Scale Set，添加同名标签并关闭 Runner 自动更新。已存在的集合沿用原有标签和设置。只为同一集合运行一个监听者。
2. 将[手动测试工作流](../../examples/workflow.yaml)的 `runs-on` 改为目标池的标签。不要直接沿用依赖其他标签的旧路由。先用一个允许的仓库验证，再逐个接入。
3. 对独立池检查日志里的 `pool` 和实例 ID，确认两个仓库没有复用同一实例。对共享池检查组成员列表，确认只有预期仓库获得权限。
4. 外部删除集合后，重启控制器重新解析集合。切换仓库或组前按[运维步骤](../../docs/operations.md)排空原池。

监听者用官方 SDK 长轮询并领取任务。会话重建后以最新任务统计为准，事件可能重放。JIT 配置只用于一次启动。删除 Runner 前会核对名称和 Scale Set ID。更多细节见[调度与恢复](../../docs/architecture.md)。本地测试使用 HTTPS 模拟服务，仍需实际账户验证组织授权和路由。

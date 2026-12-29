[首页](../../README.md) / 腾讯云

# 腾讯云 CVM 竞价实例与 TAT

从[腾讯云多地域模板](../../config.example.yaml)开始。控制器使用腾讯云官方 Go SDK，CVM API 版本为 `2017-03-12`。同一进程中的腾讯云池共享一组客户端和请求限速。

## 准备一个可用区

1. 选择支持竞价购买的机型，检查账号竞价配额和该机型可用的系统盘。每个地域准备本地自定义镜像，安装 TAT Agent 和 [Runner 脚本](../../guest/README.md)。
2. 将同地域的镜像、VPC、安全组和子网填入 `regions`。如 `ap-hongkong-2` 对应一个真实的 `subnet-...`。仅填写具备所需出站能力的可用区。
3. 将 `TENCENTCLOUD_SECRET_ID` 和 `TENCENTCLOUD_SECRET_KEY` 注入控制器。临时凭据还需 `TENCENTCLOUD_SESSION_TOKEN`。用 `./spot-ci plan -config config.yaml` 检查报价。

## 按角色授予 CAM 权限

| 用途 | API 动作 | 资源范围 |
| --- | --- | --- |
| 库存和报价 | `cvm:DescribeZoneInstanceConfigInfos`、`cvm:InquiryPriceRunInstances` | 前者为操作级权限，后者涉及实例、镜像和系统盘 |
| 购买 | `cvm:RunInstances` | 实例、镜像、盘、安全组、VPC、子网和创建时的资源标签 |
| 下单支付 | `finance:trade` | 按账号下单要求授权。询价成功仍可能在创建时被拒绝，参见[腾讯云子账号购买权限](https://cloud.tencent.com/document/product/598/18795) |
| 查询和释放 | `cvm:DescribeInstances`、`cvm:TerminateInstances` | 查询须能发现尚未写回实例 ID 的机器。释放权限尽量限制到受管资源 |
| 远程执行 | `tat:DescribeAutomationAgentStatus`、`tat:RunCommand`、`tat:DescribeInvocationTasks` | 限定在受管实例，命令在云主机上以 root 运行 |

控制器需要以上各项。独立清理身份仅需查询和释放。授权时对照 [CVM CAM 资源表](https://cloud.tencent.com/document/product/598/69910) 和 [TAT 访问管理](https://cloud.tencent.com/document/product/1340/56294)，实测目标账号和地域能否创建带标签实例。程序在创建调用中传入标签，不单独调用标签 API。

## 询价和出价的区别

- [查询可售机型](https://cloud.tencent.com/document/api/213/17378)时筛选 `SPOTPAID`、指定机型和可用区。仅对 `SELL` 且未标明缺货的组合继续询价。
- [创建前询价](https://cloud.tencent.com/document/api/213/15726)按单台实例提交镜像、机型、系统盘、网络、安全组和带宽。带宽为零时不申请公网 IP。正值时请求公网 IP，默认使用 `BANDWIDTH_POSTPAID_BY_HOUR`。设置 `internet_billing: traffic` 时，询价和购买均使用 `TRAFFIC_POSTPAID_BY_HOUR`，`bandwidth_mbps` 为出站带宽上限。计费方式可用性依账号和地域而异。
- 对 [API 小时报价](https://cloud.tencent.com/document/api/213/15753)使用首个小时价格档，优先取 `UnitPriceDiscount`，缺失时取 `UnitPrice`。按带宽计费时，实例和带宽小时报价相加后参与排序和预算筛选。按流量计费时，仅实例小时报价参与排序和预算筛选，每 GB 单价在 `plan` 中单列。部分询价失败时保留其余有效结果。
- 购买时 `SpotOptions.MaxPrice` 取池的 `max_hourly_price`，按一次性竞价提交。这项出价限制作用于竞价部分。市场价格会变化，磁盘、网络和付费镜像等也可能产生费用。详见[竞价计费](https://cloud.tencent.com/document/product/213/17816)和[计费常见问题](https://cloud.tencent.com/document/product/213/17817)。

## 生命周期和接口限制

[RunInstances](https://cloud.tencent.com/document/api/213/15730) 每次请求一台，传入稳定的 `ClientToken` 和[四个租约标签](../../docs/architecture.md)。返回 ID 只表示购买请求被接受，之后仍可能处于 `PENDING` 或进入 `LAUNCH_FAILED`。

- 只有明确的库存错误，如 `InvalidParameterValue.InsufficientOffering`，会触发换候选。权限、配额、配置或出价被明确拒绝时先退避。超时、限流、内部交易错误、未知结果或异常成功响应均先保留原租约。
- [DescribeInstances](https://cloud.tencent.com/document/api/213/15728) 按 `tag:spot-ci-owner` 分页读取并再次核对标签。单页失败会使本地域查询失败。新建与释放后的可见性可能有延迟。
- [TerminateInstances](https://cloud.tencent.com/document/api/213/15723) 提交释放请求。实例已消失、正在释放或已终止的特定错误按幂等成功处理。最终结果需重新查询。
- 客户端对可售机型查询、实例列表各限每秒 32 个请求，询价、购买和释放各限每秒 8 个请求。每个接口最多 4 个并发。只读请求遇到限流可额外重试两次，间隔 200ms 和 400ms。购买和释放重试由调度器管理。

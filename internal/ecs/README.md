[首页](../../README.md) / 阿里云

# 阿里云 ECS 后端

配置 `provider: aliyun`，以 [阿里云示例](../../examples/aliyun.yaml) 为起点。`subnets` 将可用区 ID 映射到 vSwitch ID，交换机和安全组须属于同一 VPC。镜像须为已安装并启动 Cloud Assistant Agent 的 Linux 镜像。控制器从 `ALIBABA_CLOUD_ACCESS_KEY_ID` 和 `ALIBABA_CLOUD_ACCESS_KEY_SECRET` 读取 RAM 凭据，使用 STS 时同时设置 `ALIBABA_CLOUD_SECURITY_TOKEN`。

## 库存和报价

- 通过 `DescribeAvailableResource` 查找已配置可用区中的 Spot 规格，再按规格检查指定系统盘类别和容量。单个客户端最多并发四个库存或询价请求。部分候选查询失败时，仍返回成功报价。[库存查询](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-describeavailableresource)
- 通过 `DescribePrice` 请求单台实例的小时报价，包括镜像、系统盘类别和容量。依据 API 返回的成交价筛选候选。`max_hourly_price` 使用云账号的报价币种，中国站为 CNY，国际站为 USD。[价格查询](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-describeprice)
- 采购选择 `SpotWithPriceLimit`，保护期为一小时，抢占后释放。计算实例的最高出价为配置上限减去报价中计算之外的费用，再向下取整到 API 支持的三位小数。报价缺少计算明细时跳过该候选并报告错误。`bandwidth_mbps` 为正时使用按流量计费的公网出口。公网流量、独立计费的云市场镜像和其他未计入报价的服务可能另行收费。[创建实例](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-runinstances) · [抢占式实例计费](https://help.aliyun.com/zh/ecs/spot-instance)

## 实例与云助手

- 创建时以租约标识作为 `ClientToken`，同时写入 `spot-ci-owner`、`spot-ci-pool`、`spot-ci-lease` 和 `spot-ci-expires`。到期时间使用 Unix 秒。明确缺货才切换候选，网络超时、限流、内部错误或无法识别的采购结果保留原请求以便重试。[创建实例](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-runinstances)
- `ListTagResources` 根据所有者标签分页查找实例。`DescribeInstances` 按实例 ID 批量取得状态，并再次核验所有者标签。`DeleteInstance` 直接请求强制释放，云端确认实例已不存在时也视为成功。[标签查询](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-listtagresources) · [查询实例](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-describeinstances) · [释放实例](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-deleteinstance)
- `RunCommand` 通过云助手以 `root` 运行一次性 shell 脚本。`DescribeInvocationResults` 确认目标实例退出码为 0 后返回合并的标准输出和标准错误。编码后的脚本上限为 24 KB，输出截断视为失败，调用方取消等待后云助手仍可能继续执行。JIT 配置在提交前由一次性 age 公钥加密。[执行命令](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-runcommand) · [查询执行结果](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-describeinvocationresults)

## RAM 权限

控制器调用 `ecs:DescribePrice`、`ecs:ListTagResources`、`ecs:DescribeInstances`、`ecs:RunInstances`、`ecs:DeleteInstance`、`ecs:RunCommand` 和 `ecs:DescribeInvocationResults`。按各 API 的 RAM 授权表选择资源范围，尤其是 `RunInstances` 涉及的实例、盘、镜像、安全组、VPC 和交换机。`DescribeAvailableResource` 的操作文档列为无需单独授权。独立清扫只需实例标签、实例查询和释放权限。[创建权限](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-runinstances) · [库存权限](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-describeavailableresource) · [云助手权限](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-runcommand)

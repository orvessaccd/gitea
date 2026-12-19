# 云 Runner 站点管理指南

拥有完整站点管理权限的管理员可接入阿里云 ECS 和腾讯云 CVM。每台实例只为一个 Actions 作业注册临时 Runner，作业结束后回收。用户可在 `/-/prices` 查看人民币价格表。管理员可在 `/-/AdminTools/cloud-runners?tab=pricing` 试算，无需配置云密钥。

**云账号和资源池都启用后，匹配的排队作业就可能产生真实费用。** 池标签和计价组名用于选择运行环境，全站可用。首次使用建议选择独立的测试网络，限制并发为 1，设置非零月采购预算，并在云控制台另设费用告警。

## 准备站点、网络和镜像

- 开启 Actions，将 `[server] ROOT_URL` 设为云主机能访问的 HTTPS 站点地址，证书须受信任。不要使用 `localhost`、回环地址或带账号、查询参数、片段的 URL。站点服务器需要通过 HTTPS 调用所选云厂商的 API。保持计划任务 `[cron.cloud_runners]` 开启，默认启动时执行，之后每 20 秒检查队列和回收状态。
- 为构建划分独立 VPC 或子网。默认关闭公网入站，按需放通站点、Git、镜像仓库和工作流依赖的出站访问。公网带宽填 0 时，需自备内网路由或 NAT 出口。正数会申请公网地址并按流量付费。避免让作业容器访问生产内网、云元数据和宿主机 Docker 套接字。
- **云主机镜像**需预装 Linux、cloud-init、systemd、GNU `timeout`、Docker 和支持 `--ephemeral` 的 [Gitea Runner 2.x](https://docs.gitea.com/runner/2/registration/) 或 [act_runner 0.2.12 及以上版本](https://docs.gitea.com/1.25/usage/actions/act-runner/)。确认 Docker 可启动、实例能执行用户数据。阿里云镜像还需支持 [IMDSv2](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-runinstances)。不要预注册 Runner、写入云密钥或绑定实例角色。
- **作业容器镜像**需预先拉取到云主机镜像中，填写完整镜像引用，如 `registry.example.com/ci/build:2026.12`。不加 `docker://`，不附带命令参数。镜像中应有工作流需要的 shell 和工具。保留[容器隔离设置](https://docs.gitea.com/runner/2/configuration/)，不要启用特权容器。
- **出网计量**需要 Python 3（建议 3.8 及以上）、curl 7.55 及以上和支持 JSON 输出的 [nftables](https://netfilter.org/projects/nftables/manpage.html) 命令 `nft`。内核须支持 `inet` 表、输入和转发链、连接跟踪、ICMPv6、配额与计数器。脚本在专用主机创建 [Docker 自定义网桥](https://docs.docker.com/engine/network/drivers/bridge/) `gitea-ci`、接口 `br-gitea-ci` 和表 `inet gitea_ci`。制备镜像时不要提前创建这些对象，不使用 host 网络、自定义转发路径或挂载 Docker 套接字。
- **上报通路**需允许宿主机向站点 `ROOT_URL` 下的 `/api/actions/runner/egress` 发送 HTTPS POST 请求。反向代理须保留 `Authorization` 请求头，不要将令牌写入日志。

## 云账号权限

为站点单独创建子账号，按所选区域、镜像、磁盘、网络和安全组限制权限。以下列出程序直接调用的接口，创建权限还须覆盖所引用的资源及创建时绑定标签的操作。询价仅在管理员主动查价时使用。

| 云账号 | 创建和回收 | 定时释放 | 询价 |
| --- | --- | --- | --- |
| 阿里云 RAM，使用 AccessKey ID 和 AccessKey Secret | [ecs:RunInstances](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-runinstances)、[ecs:DescribeInstances](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-describeinstances)、[ecs:DeleteInstance](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-deleteinstance) | [ecs:ModifyInstanceAutoReleaseTime](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-modifyinstanceautoreleasetime) | [ecs:DescribePrice](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-describeprice) |
| 腾讯云 [CAM](https://cloud.tencent.com/document/product/598/69910)，使用 SecretId 和 SecretKey | [cvm:RunInstances](https://cloud.tencent.com/document/api/213/15730)、[cvm:DescribeInstances](https://cloud.tencent.com/document/api/213/15728)、[cvm:TerminateInstances](https://cloud.tencent.com/document/api/213/15723) | [cvm:DescribeInstancesActionTimer](https://cloud.tencent.com/document/api/213/103950)、[cvm:DeleteInstancesActionTimer](https://cloud.tencent.com/document/api/213/103951)、[cvm:ImportInstancesActionTimer](https://cloud.tencent.com/document/api/213/103949) | [cvm:InquiryPriceRunInstances](https://cloud.tencent.com/document/api/213/15726) |

额外的云监控权限只用于核对采购量。计量和限额由主机独立执行。

| 云厂商 | 站点需要的权限和出站地址 | 采集口径 |
| --- | --- | --- |
| 阿里云 | [cms:QueryMetricList](https://help.aliyun.com/zh/cms/cloudmonitor-1-0/developer-reference/api-cms-2019-01-01-describemetriclist)，`metrics.<地域>.aliyuncs.com` | 调用 `DescribeMetricList`，将每个公网 IP 的 [VPC_PublicIP_InternetOutRate](https://help.aliyun.com/zh/cms/cloudmonitor-1-0/user-guide/overview-of-basic-and-operating-system-monitoring) 每分钟平均 bit/s 乘 60 再除以 8，按实例汇总 |
| 腾讯云 | [monitor:GetMonitorData](https://cloud.tencent.com/document/api/248/31014)，`monitor.tencentcloudapi.com` | 按实例 ID 取 `QCE/CVM` 的 [AccOuttraffic](https://cloud.tencent.com/document/product/248/6843) 每 60 秒合计值，程序按 MB × 1,048,576 转成字节。超出免费调用额度可能产生额外监控 API 费用 |

## 从建池到首个作业

1. 在「云账号」`/-/AdminTools/cloud-runners?tab=accounts` 新建账号并启用。账号和资源池创建时默认停用。站点使用 `[security] SECRET_KEY` 加密保存云密钥，妥善备份该密钥。实例通过一次性令牌注册。
2. 在「资源池」`/-/AdminTools/cloud-runners?tab=pools` 选择账号，填写地域、可用区、主机镜像 ID、规格、VPC、子网、同一网络的安全组、系统盘、带宽和作业容器镜像。阿里云的子网字段填交换机 ID。设置并发上限、月采购预算及出网采购价。
3. 先为每个池分配唯一标签，例如 `ali-linux-2c4g`、`qcloud-linux-2c4g`。要让两家云随机承接同一种作业，把两个池的计价组都填成 `ci-linux-x64`，并保证规格、架构和工具兼容。留空时该池按自己的标签单独定价。标签和组名不区分大小写，禁用 `host`，请避开其他池和自托管 Runner 的标签。
4. 在「成本试算」选择池并保存抢占式小时采购价和定价规则。若允许延长作业，另填按量实例的小时采购价。再到 `/-/AdminTools/prices` 核对站点单价和单台出网限额。需要控制用户月度总额时，在 `/-/AdminTools/quotas?tab=policies&resource=cny_micros` 设置[每月人民币额度](enterprise-operations.zh-CN.md)。
5. 确认费用后启用池，在价格表中核对计价组和时价。在测试仓库添加 `.gitea/workflows/cloud-check.yml`，从 Actions 手动运行一次。工作流的 `runs-on` 填一个计价组名或池标签，不使用标签组合或 Runner 组。
6. 在「实例与用量」`/-/AdminTools/cloud-runners?tab=instances` 按作业 ID 或实例 ID 查看创建、注册、领取作业和回收状态。检查作业日志、用量明细和云控制台中的实例释放结果。

```yaml
name: 云 Runner 检查
on: workflow_dispatch
jobs:
  check:
    runs-on: ci-linux-x64
    steps:
      - run: echo "Runner ready"
```

## 跨云选池与统一定价

填计价组名时，平台随机排列组内已启用账号下的已启用池，按并发、预算等条件选择可用池。填某个成员的独立标签时只选该池，仍按整组价格扣费。云端创建结果不明时，平台先按原实例标识核对，避免另开一台重复付费。

同一计价组分别计算普通作业和延长作业的人民币时价。先计算各池定价，再取该档所有已启用成员的**最高单价**。延长档仅包含允许长任务的池。繁忙或采购预算不足的池仍参与定价。提交实例创建请求前，系统保存组时价、用户出网单价、单台上限和所选池的采购价，调价不影响已有实例。

| 单池定价模式 | 提供给计价组比较的候选时价 |
| --- | --- |
| 站点时价 | 使用站点 Runner 时价，站点时价为 0 时采用该档采购时价 |
| 基准时价乘系数 | 从自填基准、站点时价、该档采购时价中依次取首个正值，再乘系数。系数 0 只将本池候选价设为 0 |
| 成本加价 | 该档采购时价 ×（1 + 加价率） |
| 对齐目标价 | 使用指定的正数时价 |

例如，阿里云每小时采购 0.60 元，加价 25% 得 0.75 元。腾讯云每小时采购 0.80 元，加价 25% 得 1 元。两个池同属普通档，用户无论分到哪家都按 1 元/小时计。作业执行 900 秒、出网 0.2 GB，按默认出网单价合计扣 **0.45 元**，其中时长 0.25 元、出网 0.20 元。计价系数只用于算单价，不再放大秒数。

### 用户月额度与站点采购预算

| 项目 | 用户、组织或企业的月额度 | 资源池采购预算 |
| --- | --- | --- |
| 计算 | 实际作业秒数 ÷ 3,600 × 组时价 | 从创建到确认回收的秒数 ÷ 3,600 × 所选池采购时价 |
| 出网 | 作业上报的已放行公网字节 ÷ 10⁹ × 站点出网单价 | 同一上报量按该池出网采购价估算。采购价为 0 表示未知，成本合计和差额未包含这部分 |
| 账期 | 账户结算时区，时长和出网与存储时长、站点上传及下载共用月额度 | 每个池按 UTC 自然月单独控制，预算 0 表示不限 |

试算表按输入的执行秒数、占机秒数和出网 GB 计算。草稿替换本池原价并模拟启用后再比较组最高价。出网量超过单机上限时仍按输入值试算并提示，线上执行会限流并停止。成本估算向上取整到微元，用户侧试算分项向下取整，实际月账本累计不足一微元的余数。

- 主动查价需要启用账号。阿里云取实例规格的计算价格，未含系统盘、镜像和流量。腾讯云取[初始时段的实例小时价](https://cloud.tencent.com/document/api/213/15753)，另计的公网流量不在其中。只采用人民币报价，无法询价时可手填。查价和试算均须另行保存才影响后续作业。
- 创建前预留执行上限加 17 分钟的采购成本，其中注册 10 分钟、领取 5 分钟、清理 2 分钟。普通 60 分钟作业先预留 77 分钟成本，另按单台出网总上限预留流量采购费。跨月占机按时间切分，流量按上报月归属，可能跨月时各涉及月份都为剩余流量留足预算。实例释放后按实结算，最终金额以云厂商账单为准。

## 出网计量、限额和核对

单台 Runner 默认最多出网 **1 GB**，用户价 **1 元/GB**。1 GB 为 1,000,000,000 字节。在 `/-/AdminTools/prices` 填写大于 0 的上限，例如 0.5 GB。此上限适用于整台实例的生命周期，跨月不重置。公网带宽字段的 Mbps 控制速率。月度流量和人民币硬上限也可限制任务。

- **用户用量**取 nftables 转发层放行的字节。作业和服务容器经 Docker 网桥发往公网的 IPv4、IPv6 流量共用上限。内网、回环、宿主机的 Runner 回调、镜像拉取等不计入。超过单台限额的包先丢弃，丢弃的字节不收费。
- **计数上报**首次收到 HTTP 204 后才启动 Runner，此后每 15 秒上报累计值，服务端仅记录新增字节。单台上限由主机逐包执行，账户余额在上报时检查，已发出的流量照实记录。HTTP 409 或连续 3 次上报失败会停止运行。正常退出时先冻结流量，最多尝试 3 次终报。实例失联时可能缺少最后一段数据。
- **云端监控**只核对直接分配公网 IP 且有实例 ID 的机器。计划任务 `[cron.cloud_runner_egress]` 默认启动时执行，之后每 5 分钟检查，按 UTC 整分钟汇总，预留至少 2 分钟数据延迟。释放后约 10 至 15 分钟复查，不完整时在释放后一小时内继续尝试。[监控延迟或实例已销毁](https://cloud.tencent.com/document/faq/248/54788)、缺权限、账号已停用均可能导致缺项。缺报不能当成零用量。云端整机数据可能包含宿主机流量，不覆盖共享 NAT 的完整用量，不替代主机上报，也不重复扣费。

## 一小时限制和延长申请

普通托管云作业从领取时起最多运行 60 分钟。同一仓库、同一工作流文件、同一 YAML 作业键连续 5 次由平台在 60 分钟处强制截止，才可申请延长。矩阵中的同一次运行和尝试只计一次。正常完成或普通失败会重置计数。主动取消、运行环境中断和工作流自设超时不计入。例如，显式设置 `timeout-minutes: 60` 触发的超时不算平台超时。

个人用户可为自己申请，组织由组织所有者申请，企业由企业所有者或管理员申请。在相应「用量与配额」或「资源用量」的 `?tab=runtime` 提交理由，待审时可撤回。站点管理员在「时长审批」`/-/AdminTools/quotas?tab=runtime` 核对最近五次记录后批准或拒绝，也可撤销已有批准。申请人不能自行审批。

批准作用于所选个人、组织或企业范围内的后续托管云作业，企业下的组织继承企业授权。站点安全上限由 `[actions] ENDLESS_TASK_TIMEOUT` 控制，默认 3 小时。上限超过一小时且资源池允许长任务时，已获批范围内的作业从创建实例起就使用按量价格，即使提前结束也按该价格估算。更短的工作流超时和资源策略依然生效。审批不增加月额度，也不改变自托管 Runner 的时限。

## 回收与故障处理

**云实例保护期从创建开始，作业时限从领取开始。** 对支持定时释放的实例，普通作业创建时预设一小时后释放，长任务预设站点安全上限加 15 分钟。领取后尝试将释放时间调整到实际截止时间后 2 分钟。正常结束时最多等待 30 秒收取出网终报，取消、超时、中断或出网超限会直接进入回收。

- **阿里云 ECS** 使用自动出价，设置 `SpotDuration=1` 请求[创建后首小时保护](https://help.aliyun.com/zh/ecs/spot-instance/)。开机和注册也占用保护期，超过首小时仍可能被回收。云端释放时间采用 UTC，精确到分钟，须至少提前 30 分钟设置。
- **腾讯云 CVM** 使用[波动型竞价实例](https://cloud.tencent.com/document/product/213/17816)，没有首小时保护。程序对竞价实例依靠站点回收和机内关机保护，只有按量实例配置云端定时销毁。关机后仍可能计费，务必核对实际销毁状态。
- **任务未启动或显示「运行环境已中断」** 时，先查实例页的内部原因。排队时检查单个标签、开关、并发、预算和额度。启动后无法注册时检查 cloud-init、Docker、出站网络、站点证书及系统时间。不要把用户数据、注册令牌和云密钥贴到工单中。
- **回收迟迟未完成** 时，保留站点服务和云账号权限，检查云 API 访问及删除权限。按实例 ID、`gitea-ci-` 开头的实例名和 `gitea-managed-by=gitea-ci`、`gitea-ci-token` 标签交叉确认归属。不要改名或移除标签。恢复权限后等待自动重试，必要时由云管理员核实后手动释放，并复查账单。
- **计划维护或轮换密钥** 时，先停用池，等待所有实例确认释放后再停服务或撤销旧密钥。编辑账号时两项凭据留空即保留，轮换须同时更新。仍有活跃实例时无法更换密钥或删除账号。删除账号前先移除引用它的池。

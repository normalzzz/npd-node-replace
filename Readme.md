# npd-node-replace v2

npd-node-replace 在 Amazon EKS 上监控由 Auto Scaling Group（ASG）管理的工作节点。它把 Node Problem Detector（NPD）上报的事件和节点 Ready 状态变化写入 `NodeIssueReport`（NIR），按节点标签选择 `ToleranceConfig` 策略，决定发送 SNS 告警、重启 EC2 实例或替换节点。控制器跳过 Karpenter 的 NodeClaim 节点和 Fargate 节点。

| 我想了解 | 阅读入口 |
| --- | --- |
| 什么情况下会动节点？ | [两种触发条件](#什么时候会处理节点) · [策略字段与计分示例](#配置节点策略) |
| 怎样从只告警开始部署？ | [准备集群和权限](#准备集群和权限) · [配置并安装](#配置并安装) |
| 报告中的阶段是什么意思？ | [NIR 状态转换图](#nodeissuereport-状态转换) · [重启](#重启) · [替换](#替换) · [告警与冷却清理](#告警与冷却清理) |
| 怎样定位处理停在哪一步？ | [跟踪单个节点](#查看策略和处理结果) · [常见排查场景](#常见排查场景) |
| 仍在使用 v1？ | [v1 README 与旧版状态转换图](https://github.com/normalzzz/npd-node-replace/blob/d5cbb299843618a3aadd760f8095aa8a411d152d/Readme.md#nodeissuereport-生命周期) · [v1 与 v2 的差异](./docs/v1-vs-v2.md) · [升级步骤](./Readme-v2.md#从-v1-升级到-v2) |

## 什么时候会处理节点

| 入口 | 何时触发 | 如何选择动作 |
| --- | --- | --- |
| NPD 事件 | EventController 接收目标为 Node 的 NPD 事件，按 Reason 把消息和时间写进报告。匹配策略后，在滑动时间窗口内累计分数，达到 `bucketSize` 即触发。 | 首次达到阈值使用策略的 `action`。在冷却期内再次达到阈值使用 `escalateOperation`。未匹配策略的事件仍可记录，未配置分数的 Reason 贡献 0 分。[事件来源与过滤](./pkg/controller/eventcontroller.go#L437) · [常见 NPD 事件](./npd-events-summary.md) |
| 节点 Ready 状态变化 | NodeController 观察到 Ready 从 True 变为 False（NotReady）或 Unknown，记录状态并等待宽限期后复查。 | 复查时已恢复 Ready，有事件记录就更新报告，没有事件记录就删除报告。若仍异常且报告处于空闲阶段，则直接请求 `replace`，无需累计事件分数。已有重启或替换阶段时继续原流程。[节点复查实现](./pkg/controller/nodecontroller.go#L215) |

**`action: paging` 只决定事件满分时的动作。** 如果希望一个节点组在上述两条路径都只告警，请使用 `allowOperation: false`。在 v2.0.4 中，持续 NotReady/Unknown 的节点未匹配策略或策略禁止操作时，控制器保留报告并发 SNS 告警。匹配且允许操作时，替换请求还会经过 `dryRun` 和并发检查。**v2.0.3 的复查路径对未匹配策略的节点也可能执行替换。** [版本变更](https://github.com/normalzzz/npd-node-replace/commit/d5cbb29)

## 使用 Helm 部署

### 准备集群和权限

1. 在要监控的工作节点上运行 NPD。用 `kubectl get nodes -L eks.amazonaws.com/nodegroup` 查到目标节点组的标签值，后面将它填入策略。[NPD 安装说明](https://github.com/kubernetes/node-problem-detector#installation)
2. 在目标区域准备 SNS Topic，确认运维人员的订阅已生效。控制器的 IAM 角色需要 `sns:Publish`、`ec2:DescribeInstances`、`ec2:RebootInstances` 和 `autoscaling:DetachInstances` 权限。使用 IRSA 时，角色信任策略中的命名空间和 ServiceAccount 要与部署一致，下面使用 `npd-system/npd-node-replace-sa`。[IAM 策略与 IRSA 示例](./Readme-v2.md#iam-权限配置)
3. 可将控制器部署在覆盖 `npd-system` 的 Fargate Profile 上，以便工作节点维护期间继续运行。启用实际重启或替换前，确认其他节点能接收被驱逐的 Pod，并检查 CoreDNS 等关键服务的副本分布和 PodDisruptionBudget（PDB）。[EKS Fargate 配置](https://docs.amazonaws.cn/eks/latest/userguide/fargate-getting-started.html) · [Kubernetes PDB](https://kubernetes.io/docs/tasks/run-application/configure-pdb/)

### 配置并安装

将下列内容保存为 `values.yaml`，替换区域、两个 ARN 和节点组名称。示例让 Helm 创建 ServiceAccount，并将目标组设为只告警。如果已用 eksctl 创建并授权同名 ServiceAccount，将 `sa.serviceAccount.create` 设为 `false`，由已有账号提供 IAM 角色。[Chart 默认值](./charts/npd-node-replace-v2/values.yaml)

```yaml
npdNodeReplace:
  env:
    awsRegion: "<region>"
    snsTopicArn: "<sns-topic-arn>"
    nodeDoubleCheckGraceTime: 5

sa:
  serviceAccount:
    create: true
    annotations:
      eks.amazonaws.com/role-arn: "<iam-role-arn>"

toleranceConfig:
  create: true
  name: cluster-tolerance-policy
  configs:
    - nodeLabel: "eks.amazonaws.com/nodegroup=general-compute"
      allowOperation: false
      action: reboot
      bucketSize: 80
      eventWindowInMinutes: 45
      cooldownTimeInMinutes: 20
      escalateOperation: paging
      maxConcurrentActions: 1
      eventScores:
        - eventName: OOMKilling
          score: 20
        - eventName: KernelOops
          score: 40
```

以下命令安装与本文行为对应的 v2.0.4。首次安装时，Chart 会创建两种 CRD、控制器 Deployment 及所需 RBAC。Chart 默认启动两个副本，通过同命名空间的 Lease 选出一个执行操作的 Pod。使用自建镜像时，在 values 中指定 `npdNodeReplace.image.repository` 和 `npdNodeReplace.image.tag`。[镜像构建](./Readme-v2.md#镜像构建) · [Chart 模板](./charts/npd-node-replace-v2/templates)

```bash
helm repo add npd https://normalzzz.github.io/npd-node-replace/
helm repo update
helm upgrade --install npd-node-replace-v2 npd/npd-node-replace-v2 \
  --version 2.0.4 --namespace npd-system --create-namespace -f values.yaml
kubectl rollout status -n npd-system deployment/npd-node-replace-v2
kubectl get lease -n npd-system npd-node-replace-leader
kubectl get toleranceconfig cluster-tolerance-policy -o yaml
```

安装成功后，Lease 的 `HOLDER` 一栏应显示 Pod 名称，策略中应能看到目标节点组和 `allowOperation: false`。

**从 v1 升级时**，把 ConfigMap 中按次数触发的规则换算成分数，并更新已有 NIR 的 CRD 定义。Helm 升级时会跳过 `crds/` 中已有的定义。v1 Chart 将 NIR CRD 作为模板管理，如果要保留历史报告，请在卸载 v1 前导出。[v1 升级步骤](./Readme-v2.md#从-v1-升级到-v2) · [v2 CRD 定义](./config/crd)

## 配置节点策略

`ToleranceConfig` 是集群级资源。每个 `spec.configs[]` 条目描述一组节点。上例由 Helm 把 `toleranceConfig.configs` 写入该资源。修改 values 后重新执行上面的 `helm upgrade --install` 即可。若要独立管理策略，安装时设置 `toleranceConfig.create: false`，再按多节点组示例创建自己的资源。控制器监听策略变更，后续事件和待分派动作会读取当前规则。[多节点组策略示例](./examples/toleranceconfig-sample.yaml) · [策略 CRD 字段](./config/crd/nodeissuereporter.xingzhan.io_toleranceconfigs.yaml)

| 字段 | 怎样配置、何时生效 |
| --- | --- |
| `nodeLabel` | 单个 `key=value`，按标签值精确匹配。控制器使用遍历时遇到的第一条匹配规则。让各组标签互斥，避免同一节点匹配多份策略。 |
| `eventScores`、`eventWindowInMinutes`、`bucketSize` | 以 Kubernetes Event 的 `reason` 配置分数。收到新事件时，按窗口内且晚于 `lastActionTime` 的消息重新计算。总分大于或等于阈值时选定动作、清零分数并写入 `lastActionTime`。 |
| `action`、`allowOperation` | `action` 可选 `reboot`、`replace` 或 `paging`。设为 `allowOperation: false` 时，待处理动作转为 SNS 告警。 |
| `dryRun` | 设置 `allowOperation: true` 和 `dryRun: true` 可收到带有拟执行动作的试运行通知。确认动作和节点组符合预期后，将 `dryRun` 设为 `false` 即可启用实际操作。 |
| `cooldownTimeInMinutes`、`escalateOperation` | 冷却从满分时记录的 `lastActionTime` 起算。设置正数时配套指定 `replace` 或 `paging`，决定冷却期内再次满分时的动作。 |
| `maxConcurrentActions` | 派发前统计匹配该标签且处于活动阶段的 NIR 数量。达到上限则排队重试，0 表示不限。 |

在 `general-compute` 节点组，45 分钟内依次记录两次 `OOMKilling` 和一次 `KernelOops`，分数为 20 → 40 → 80。按上面的只告警配置，此时会收到 SNS 通知，报告的分数回到 0。若将同一规则改为允许实际操作，首次满分会重启节点。如果重启完成后，在首次满分起算的 20 分钟内又发生两次 `KernelOops`，新的 80 分会触发升级告警。重启后，首次触发的三条记录仍保存在报告中，后续计分会跳过它们。[计分实现](./pkg/controller/eventcontroller.go#L130) · [动作分派实现](./pkg/controller/nIRcontroller.go#L779)

## NodeIssueReport 状态转换

`spec.nodestatus` 记录节点健康状态（`Ready`、`NotReady`、`Unknown`），`spec.action` 记录待执行的动作，`spec.phase` 表示该动作执行到了哪一步。在 `phasenone` 阶段，若 `action=none`，报告可以继续累积分数。若已有待处理动作，控制器会检查策略并分派。下图使用 `kubectl` 实际显示的阶段值，终点表示报告已删除。[API 中的状态取值](./pkg/apis/nodeIssueReport/v1alpha1/types.go#L112)

```mermaid
stateDiagram-v2
    [*] --> phasenone
    phasenone --> phasereboot: 分派 reboot
    phasereboot --> phaserebooted: 已驱逐 Pod 并请求 EC2 重启
    phaserebooted --> phasenone: 节点 Ready 并恢复调度
    phasenone --> phasereplace: 分派 replace
    phasereplace --> phasedetached: 旧实例已脱离 ASG
    phasedetached --> phaseneejoined: 找到同组 Ready 节点
    phaseneejoined --> phasedrained: 已处理旧节点上的 Pod
    phasedrained --> [*]: 通知并清理旧 Node 和 NIR
    phasenone --> phasenone: 普通告警或试运行结束
    phasenone --> [*]: 升级告警完成或空闲报告冷却到期
```

### 重启

1. 进入 `phasereboot` 后，控制器先 cordon（停止新 Pod 调度到该节点），再 drain（驱逐 Pod）。驱逐成功后调用 EC2 `RebootInstances`，发出 `reboot-started` 通知并进入 `phaserebooted`。
2. 进入 `phaserebooted` 后，控制器检查距本轮 `lastActionTime` 是否已满 2 分钟，以及节点当前是否 Ready。两个条件都满足后才 uncordon（恢复调度），发送 `reboot-completed`，将 `action` 重置为 `none`、`phase` 重置为 `phasenone`，保留报告用于后续计分。

这里的 2 分钟用于判断何时恢复调度。部署参数 `nodeDoubleCheckGraceTime` 控制的是节点脱离 Ready 后的复查时间，Chart 默认为 5 分钟，程序未收到环境变量时默认为 3 分钟。[重启后的 Ready 检查](./pkg/controller/nIRcontroller.go#L574) · [环境变量](./Readme-v2.md#环境变量配置)

### 替换

| 报告中的阶段 | 控制器在等待或执行什么 |
| --- | --- |
| `phasereplace` | 从节点的 `providerID` 取得 EC2 实例 ID，通过实例标签找到 ASG，再调用 `DetachInstances`。ASG 保持期望容量并补充实例。 |
| `phasedetached` | 查找同一 `eks.amazonaws.com/nodegroup` 中最近 15 分钟创建、已 Ready 的其他节点。超过 15 分钟仍未找到时，发送 `replacement-timeout` 告警并继续检查。 |
| `phaseneejoined` | 这是 `PhaseNewJoined` 写入 API 的实际拼写。控制器 cordon 并 drain 旧节点。如果报告记录为 `Unknown`，则添加 `NoExecute` 污点、尝试一次 drain，随后继续清理。 |
| `phasedrained` | 发送替换通知，删除旧的 Kubernetes Node 对象和 NIR。脱离 ASG 的旧 EC2 实例仍需由运维人员或其他自动化处理。 |

控制器通过节点组标签、创建时间和 Ready 条件识别候选节点。因此，在同组同时扩容时，其他新加入的节点也可能满足条件。[候选节点选择](./pkg/controller/nIRcontroller.go#L117) · [ASG 实例分离](./pkg/aws/awsOperator.go#L52)

### 告警与冷却清理

普通 `paging` 发出 SNS 通知后将报告恢复为空闲，继续接收事件。若冷却期内再次满分，报告会标记 `spec.escalated=true`。升级为 `paging` 时，通知成功后删除报告。升级为 `replace` 时，按上表完成替换并删除报告。[SNS 通知内容](./Readme-v2.md#sns-通知类型)

控制器每分钟检查一次空闲报告。清理要求报告已记录 `lastActionTime`、`action=none`、`phase=phasenone`，且当前匹配策略的正数冷却期已经过期。满足条件时发送 `cooldown-expired` 通知并删除报告。只记录过少量事件、一直未达到阈值的报告会保留。新建报告还通过 `ownerReferences` 关联 Node 的 UID，节点删除后 Kubernetes 可回收对应报告。[清理实现](./pkg/controller/nIRcontroller.go#L932) · [节点与报告的归属](./pkg/controller/nodecontroller.go#L58)

## 查看策略和处理结果

先在所有命名空间查找报告。NIR 的名称与节点名相同，NPD 事件创建的报告位于事件所在命名空间，Ready 状态变化创建的报告位于 `default`。

```bash
kubectl get nodeissuereports -A -w \
  -o custom-columns='NS:.metadata.namespace,NODE:.spec.nodename,READY:.spec.nodestatus,SCORE:.spec.scoreInBucket,ACTION:.spec.action,PHASE:.spec.phase,ESCALATED:.spec.escalated'
```

用上一步的命名空间和节点名查看该节点的事件记录。`spec.nodeproblems` 按 Reason 保存消息和时间，`spec.lastActionTime` 可用来判断哪些事件已参与上一轮计分。报告中的节点状态是控制器记录的值，实时状况可用 `kubectl describe node` 查看。

```bash
NODE_NAME='填入节点名'
REPORT_NS='default'
kubectl get nodeissuereport "$NODE_NAME" -n "$REPORT_NS" -o yaml
kubectl get events -A --field-selector "involvedObject.kind=Node,involvedObject.name=$NODE_NAME"
kubectl describe node "$NODE_NAME"
```

多副本部署时，从 Lease 取得当前 leader 的 Pod 名称即可查看处理日志和指标。在一个终端执行下面的命令，再在另一个终端执行 `curl -s http://localhost:9090/metrics | grep '^npd_node_replace_'`。

```bash
LEADER_POD=$(kubectl get lease npd-node-replace-leader -n npd-system -o jsonpath='{.spec.holderIdentity}')
kubectl logs -n npd-system "$LEADER_POD" --tail=100
kubectl port-forward -n npd-system "pod/$LEADER_POD" 9090:9090
```

`npd_node_replace_events_total` 按节点与 Reason 统计已记录的事件，`npd_node_replace_score_bucket_current` 显示积分水位，`npd_node_replace_nir_active` 显示报告数量。`npd_node_replace_actions_total` 在积分触发动作时递增，确认重启或替换是否完成还需查看阶段和 SNS 通知。[Prometheus 抓取配置](./Readme-v2.md#prometheus-metrics) · [指标定义](./pkg/metrics/metrics.go)

## 常见排查场景

| 现象 | 检查方法 |
| --- | --- |
| 看得到 Event，报告中没有这条记录 | 确认 `involvedObject.kind=Node`、事件时间在当前控制器启动之后、来源是受支持的 NPD monitor 或由 NPD 管理，再核对节点是否被过滤。[事件过滤实现](./pkg/controller/eventcontroller.go#L437) |
| 报告一直处于 `phasenone` | 查看 `action`、`scoreInBucket` 和 `lastActionTime`。未满分时核对节点标签、事件 Reason 和时间窗口。触发后查看是否收到了只告警或试运行通知。若 `action` 仍在等待，检查同一策略下其他报告的处理阶段和 leader 日志。[策略字段](#配置节点策略) |
| 重启长时间停在某个阶段 | 在 `phasereboot` 查看 PDB 是否允许驱逐、日志中是否有 EC2 权限错误。在 `phaserebooted` 查看节点 Ready 条件及距 `lastActionTime` 的时间。[重启条件](#重启) |
| 收到替换超时告警，旧节点还在 | 对照 ASG 活动和 `kubectl get nodes -L eks.amazonaws.com/nodegroup`，检查新实例能否加入集群并成为 Ready。[替换条件](#替换) |

在测试集群验证时，可先沿用只告警配置，观察同一节点从事件入桶、满分到分数清零的过程，再对照测试方案验证所需的动作和通知。[场景测试方案](./docs/test-plan.md) · [v2 使用手册](./Readme-v2.md) · [项目免责声明](./DISCLAIMER.md)

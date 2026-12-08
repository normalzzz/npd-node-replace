# npd-node-replace v2

**v1 用户**可以在旧版 README 中查看 NodeIssueReport（NIR）在节点重启和替换时的状态转换图。升级到 v2 时，需要将 ConfigMap 中的事件次数阈值转换为 `ToleranceConfig` 中的事件分数和处理策略。[旧版 README 与 NIR 状态转换图](https://github.com/normalzzz/npd-node-replace/blob/d5cbb299843618a3aadd760f8095aa8a411d152d/Readme.md#nodeissuereport-生命周期) · [版本差异](./docs/v1-vs-v2.md) · [升级步骤](./Readme-v2.md#从-v1-升级到-v2)

npd-node-replace 用于 Amazon EKS 的 ASG 托管节点组。它监听 Node Problem Detector（NPD）上报的事件和 Kubernetes 节点的 Ready 状态，把异常记录在 `NodeIssueReport` 中。集群管理员可以按节点组配置自动重启、替换或 SNS 告警。控制器跳过 Karpenter 和 Fargate 节点。

## 什么时候会处理节点

| 触发条件 | 控制器行为 |
| --- | --- |
| NPD 上报事件 | 按匹配的 `ToleranceConfig` 为事件计分。时间窗口内的总分达到 `bucketSize` 时，触发配置的 `action`，可选 `reboot`、`replace` 或 `paging`（仅告警）。冷却期内再次达到阈值时，可通过 `escalateOperation` 升级处理。 |
| 节点从 Ready 变为 NotReady 或 Unknown | 先记录状态，等待宽限期后复查。复查时已恢复 Ready 就结束本次检查。节点仍异常且没有正在执行的操作时，控制器评估是否替换。Helm Chart 默认等待 5 分钟，可通过 `npdNodeReplace.env.nodeDoubleCheckGraceTime` 调整。 |

**使用 v2.0.3 时请留意未匹配策略的节点。** 在这个版本中，复查时仍异常的节点即使没有匹配的策略，也可能进入替换流程。从提交 `d5cbb29` 起，未匹配策略或匹配到 `allowOperation: false` 时，控制器保留报告并发送 SNS 告警。只有匹配到 `allowOperation: true` 时才允许自动替换，且仍受该策略的 `dryRun` 和 `maxConcurrentActions` 控制。[变更记录](https://github.com/normalzzz/npd-node-replace/commit/d5cbb29)

## 使用 Helm 部署

先在目标节点上部署 NPD，并准备好 SNS Topic 和控制器使用的 IAM 角色。下面的示例通过 IRSA 授权，由 Helm 创建 `npd-node-replace-sa`。IAM 角色的信任策略需对应部署命名空间和这个 ServiceAccount。建议将控制器部署在 Fargate 上，使其在工作节点重启或替换时仍能运行。[NPD 安装说明](https://github.com/kubernetes/node-problem-detector#installation) · [IAM 权限配置](./Readme-v2.md#iam-权限配置)

将下面的内容保存为 `values.yaml`，替换区域、SNS Topic ARN、IAM 角色 ARN 和节点组名称。示例中，`general-compute` 节点组在 45 分钟内累计 80 分即告警。该组设置了 `allowOperation: false`，可用来观察哪些事件会触发策略。

```yaml
npdNodeReplace:
  env:
    awsRegion: "<region>"
    snsTopicArn: "<sns-topic-arn>"

sa:
  serviceAccount:
    create: true
    annotations:
      eks.amazonaws.com/role-arn: "<iam-role-arn>"

toleranceConfig:
  create: true
  configs:
    - nodeLabel: "eks.amazonaws.com/nodegroup=general-compute"
      allowOperation: false
      bucketSize: 80
      eventWindowInMinutes: 45
      action: reboot
      eventScores:
        - eventName: OOMKilling
          score: 20
        - eventName: KernelOops
          score: 40
```

以下命令安装发布版 Chart。将 `npd-system` 换成 IAM 信任策略和 Fargate Profile 对应的命名空间。Chart 默认使用配套的镜像。自行构建镜像时，可在 `values.yaml` 中通过 `npdNodeReplace.image.repository` 和 `npdNodeReplace.image.tag` 指定包含该提交的镜像。[镜像构建说明](./Readme-v2.md#镜像构建)

```bash
helm repo add npd https://normalzzz.github.io/npd-node-replace/
helm repo update
helm upgrade --install npd-node-replace-v2 npd/npd-node-replace-v2 \
  --namespace npd-system --create-namespace -f values.yaml
```

## 查看策略和处理结果

```bash
kubectl get toleranceconfigs
kubectl get nodeissuereports -A
kubectl logs -n npd-system deployment/npd-node-replace-v2
```

`ToleranceConfig` 是集群级资源，`nodeLabel` 按一个 `key=value` 标签匹配节点。`NodeIssueReport` 按节点记录问题，可查看 `spec.scoreInBucket`、`spec.action` 和 `spec.phase` 了解触发原因和处理进度。配置自动重启或替换前，请确认其他节点有容量接收被驱逐的 Pod，并检查 PodDisruptionBudget，尤其是 CoreDNS 的副本分布。

[v2 完整使用说明](./Readme-v2.md) · [多节点组策略示例](./examples/toleranceconfig-sample.yaml) · [NPD 事件列表](./npd-events-summary.md) · [Prometheus 指标](./Readme-v2.md#prometheus-metrics) · [项目免责声明](./DISCLAIMER.md)

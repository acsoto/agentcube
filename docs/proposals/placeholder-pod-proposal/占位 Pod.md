# 占位 Pod 设计

## SandboxPool：API 与行为

`SandboxPool` 定义 Kubernetes 集群可以为 Sandbox 预留多少资源。它是集群级单例，固定名称为 `default`，API 拒绝其他名称。控制器把预算分配给绑定到物理节点的 `SandboxNode`；每个物理节点最多一个 `SandboxNode`、一个占位 Pod。占位 Pod 是 `SandboxNode` 在 Kubernetes 中实现资源预留的方式，不是 Sandbox 实例本身。

### API

| 字段（`SandboxPool`） | 类型 | 第一版语义 |
| --- | --- | --- |
| `spec.totalResources` | `corev1.ResourceList` | 必填、day1 不可修改。全池的预留上限，不是必须占满的目标。第一版仅支持 `cpu` 和 `memory`，两项均必填且大于零。 |
| `spec.nodeSelector` | `metav1.LabelSelector` | 可选，创建后不可修改。非空时，只有标签匹配的节点才可获得新增预留。默认所有节点。 |
| `spec.maxNodeShare` | 整数百分比 | 可选，省略时默认为 `25`（25%）；显式设置时取值 `1–100`，创建后不可修改。CPU 和内存分别以 `Node.status.allocatable × 比例` 计算预留上限，向下取整到对应资源单位。 |
| `spec.minNodeResources` | `corev1.ResourceList` | 可选，创建后不可修改。单个 `SandboxNode` 首次分配的最小预算（绝对值），仅支持 `cpu` 和 `memory`，默认 `1 CPU / 2 GiB`（`cpu: "1", memory: "2Gi"`）。显式设置时须大于零且不得高于 `spec.totalResources` 对应项；分配结果低于该下限时跳过该节点。 |
| `status.observedGeneration` | `int64` | 控制器已处理的规格版本；不表示预留已生效。 |
| `status.allocatedResources` | `corev1.ResourceList` | 控制器已划给各 `SandboxNode` 的预算总和，用于计算全池剩余预算。已记账但还未创建 `SandboxNode` 的分配也计入，确认释放后才扣除。 |
| `status.pendingResize` | 可选对象（Day 2） | 控制器维护的扩缩容记录。全池同一时间最多一笔；没有进行中的调整时省略。 |
| `status.conditions` | `[]metav1.Condition` | 报告节点预留失败、扩容受限、缩容待完成等情况。没有扩容需求时，未用完预算不是异常。 |

例如：`SandboxPool.spec.totalResources` 为 `32 CPU / 128 GiB`，省略 `SandboxPool.spec.maxNodeShare`，使用默认值 `25`（25%）。若某节点可分配 `32 CPU / 128 GiB`，该节点最多预留 `8 CPU / 32 GiB`；实际还受全池剩余预算和节点资源余量限制。全池已占用 `20 CPU / 80 GiB` 时，剩下的 `12 CPU / 48 GiB` 是可申请的预算，不是容量缺口。

### 控制器行为

1. **选节点、分预算。** 未配置标签过滤时，所有物理节点都是候选；控制器仍只从符合标签条件、`Ready` 且未被 cordon 的节点中选择目标，并按 CPU 和内存分别检查全池预算、单节点上限和节点余量。节点余量基于 Kubernetes 已分配的资源请求估算。
2. **建立预留。** 控制器创建 `SandboxNode` 并下发额度。节点上的 `sandbox-manager` 生成本地 Static Pod 清单，由 kubelet 启动占位 Pod，不经过调度器选址。默认调度器通过 kubelet 发布的 Mirror Pod 看到预留。池控制器读取 `SandboxNode.status` 确认预留是否生效，不直接跟踪占位 Pod，也不在 `SandboxPool.status` 汇总其 `requests`。
3. **修改总量。** 调高上限不会立即增加预留。调低时，若新的 CPU 或内存上限低于对应的已分配量，API 拒绝修改并保留原上限；等资源释放、已分配量下降后再重试。

## SandboxNode：API 与行为

`SandboxNode` 回答两个问题：**占位 Pod 要在哪台机器上预留多少资源？这台机器现在有多少资源能分给 Sandbox，已经分出去多少？** 它由控制器创建，管理员不需要手动配置。它是集群级对象，与物理 `Node` 一一对应，但不是 Kubernetes `Node`。

### Spec：控制器下发

| 字段（`SandboxNode`） | 类型 | 用途 |
| --- | --- | --- |
| `spec.nodeRef` | `{name, uid}` | 必填，创建后不可修改。`sandbox-manager` 用 `name` 和 `uid` 确认该对象绑定到本机，避免误用删除后同名重建的节点。 |
| `spec.resources` | `corev1.ResourceList` | 必填，要预留的 CPU 和内存，两项均须大于零。`sandbox-manager` 用这两个值设置占位容器的 `resources.requests`。占位 Pod 的镜像和模板由系统管理，不放进这个 API。 |
| `spec.initialResources` | `corev1.ResourceList` | day2必填，创建后不可修改。记录首次分配的额度，作为自动缩容下限，详见缩容章节。 |

### Status：由节点更新

| 字段（`SandboxNode`） | 类型 | 用途 |
| --- | --- | --- |
| `status.allocatable` | `corev1.ResourceList` | 已生效、可分给 Sandbox 的 CPU 和内存**总量**，包括已分出去的部分。参考 `Node.status.allocatable`，但这里仅指 Sandbox 的容量。 |
| `status.committedResources` | `corev1.ResourceList` | 节点已承诺给 Sandbox 的 CPU 和内存快照，包括启动中的实例。`sandbox-manager` 定期采样本地账本，在刷新 `SandboxNode.status.lastReportedAt` 时一并更新；创建或释放单个 Sandbox 不单独写 CR。 |
| `status.placeholderPodRef` | `{namespace, name, uid}` | 当前 Mirror Pod 的引用，用于定位和排障；镜像补建后 UID 可能改变，引用存在不代表本地预留已生效。 |
| `status.conditions` | `[]metav1.Condition` | `Ready` 表示 Workload Manager 是否可将该节点作为候选，不代表一定还有余量；`Resizing`（Day 2）表示占位预留正在调整。 |
| `status.lastReportedAt` | `metav1.Time` | 最近一次更新节点状态的时间。`sandbox-manager` 定期更新 `SandboxNode.status`，即使资源量没变也刷新时间戳。 |

### 节点如何使用这些字段

1. `sandbox-manager` 只处理绑定到本机的 `SandboxNode`，核对物理 Node UID 后，在 kubelet 配置的 Static Pod 目录中维护唯一一份占位清单。`SandboxNode` 是期望状态的来源，清单由它生成。
2. 占位 Pod 的目标额度满足下文的计账条件后，更新 `SandboxNode.status.allocatable`，并将 `SandboxNode.status.conditions` 中的 `Ready` 设为 `True`。调度侧只考虑 `Ready=True` 且 `SandboxNode.status.lastReportedAt` 未过期的 `SandboxNode`。例如每 10 秒更新一次状态，时间戳超过 40 秒未刷新或尚未设置时，跳过该节点。跳过节点不影响已有 Sandbox，也不释放预留。
3. Workload Manager 用 `SandboxNode.status.allocatable - SandboxNode.status.committedResources` 估算节点余量，CPU 和内存都要够。实际能否创建以节点本地账本为准。

例如：节点总共能分 `8 GiB` 内存，一个 Sandbox 启动前就分到了 `4 GiB`。即使它现在只用了 `1 GiB`，剩下的 `3 GiB` 仍留给它；节点只剩 `4 GiB` 能分给新的 Sandbox。`SandboxNode.status.allocatable` 是 `8 GiB`，`SandboxNode.status.committedResources` 是 `4 GiB`，不需要单独保存剩余量。

## 占位 Pod

每个 `SandboxNode` 最多一个占位 Static Pod。它不运行 Sandbox、不处理流量。只要节点和 kubelet 正常、本地清单仍在，kubelet 就会尝试让它持续运行。误删 API 里的 Mirror Pod 不会停止本地 Pod，kubelet 会补建镜像；但**镜像补建前，默认调度器可能暂时看不到这份预留**。

### 实现选项

| 方案 | 做法 | 取舍 |
| --- | --- | --- |
| `pause` 容器 | 用普通容器运行时，只启动一个空闲的 `pause` 容器。使用小镜像，不加 sidecar、探针或业务卷，也不自动挂载 ServiceAccount token。 | 无需修改节点运行时配置，但仍有容器进程和 Pod 网络开销。 |
| 仅计账（专用 shim） | 参考 [PR #431](https://github.com/volcano-sh/agentcube/pull/431/files)，由专用 shim 处理占位容器的生命周期，不启动工作负载进程。占位 Pod 不承载流量，不分配独立 Pod IP，跳过独立网络命名空间和 CNI 配置。 | 需要部署 shim。使用 `hostNetwork: true` 可跳过独立 Pod 网络配置，但不等于跳过 CRI 的 Pod sandbox 生命周期。 |

### 共同约束

- **只为资源计账。** 占位 Pod 只用于让 Kubernetes 调度器看到 `SandboxNode.spec.resources` 对应的 CPU 和内存 `requests`。Sandbox 的创建、运行和网络不依赖占位 Pod；占位 Pod 暂时消失时，受影响的是 Kubernetes 对预留的计账，而不是已有 Sandbox 的运行。
- **额度确认条件。** `sandbox-manager` 在 Kubernetes API 中看到对应的 Mirror Pod，且 `Pod.spec.nodeName` 指向目标 `Node`、有效 CPU 和内存 `requests` 与待确认额度一致时，即可更新 `SandboxNode.status.allocatable`。默认调度器按已绑定的 Pod 计账，不要求 Pod `Ready=True`，也不按 `Pod.status.phase` 排除 `Pending` 或 `Failed`。这是通过 API 判断资源可计账的条件，不代表调度器缓存已经同步。
- **不参与节点压力驱逐。** kubelet 的压力驱逐逻辑直接跳过 Static Pod，不依赖容器的 `resources.limits`、`Pod.spec.priority` 或 Mirror Pod 是否存在。

## 交互

```mermaid
flowchart TD
	A["管理员创建 SandboxPool"] --> B["控制器筛选物理节点，检查池预算和节点余量"]
	B --> C["为入选节点创建 SandboxNode，设置 SandboxNode.spec.resources"]
	C --> D["sandbox-manager 写入本地 Static Pod 清单"]
	D --> E["kubelet 启动占位 Pod 并发布 Mirror Pod"]
	E --> F{"占位 Pod 已绑定到目标节点且额度匹配？"}
	F -->|"否"| G["Workload Manager 不选择该节点"]
	G -->|"状态更新后重查"| F
	F -->|"是"| H["sandbox-manager 更新 SandboxNode.status：写入 allocatable，设置 Ready=True"]
	E -.-> K["Kubernetes 调度器按 Mirror Pod 的 requests 计入预留"]
	H --> I{"有新 Sandbox 请求：节点 Ready 且状态未过期？"}
	I -->|"否"| J["跳过该节点"]
	I -->|"是"| L{"该节点的剩余 CPU 和内存都足够？"}
	L -->|"否"| J
	L -->|"是"| M["该节点可作为候选"]
```

### 如何筛选节点并分配预算

第一版用**按节点名排序的贪心分配**，不做全局装箱，也不为了用满预算而重排已有 `SandboxNode`。

1. **筛选节点。** 只考虑匹配 `SandboxPool.spec.nodeSelector`（未配置则不按标签过滤）、`Ready=True`、未被 cordon、未在删除中的物理节点。后续可扩展节点选择 API。已有 `SandboxNode` 的节点不重复分配。
2. **算两份余量。** CPU 和内存分别计算，负数按零处理。
	- **全池剩余预算** = `SandboxPool.spec.totalResources` − `SandboxPool.status.allocatedResources`。
	- **物理节点剩余资源** = `Node.status.allocatable` − 该节点上已绑定 Pod 的有效 `requests` 之和。
3. **逐节点分配。** 按节点名排序，对 CPU 和内存分别取三者的最小值：**单节点占比上限、物理节点剩余资源的 80%、全池剩余预算**。CPU 按毫核、内存按 Mi 向下取整；任一项低于 `SandboxPool.spec.minNodeResources` 就跳过该节点。先更新 `SandboxPool.status.allocatedResources` 占用预算，再用这份额度创建 `SandboxNode`。任一维全池剩余预算低于 `SandboxPool.spec.minNodeResources` 时停止。
4. **重复调谐不重复分配。** 同一个池串行做分配决定；占用预算时同时持久化待创建节点和额度，控制器重启后继续处理同一笔分配，不重复记账。用确定的节点级名称创建 `SandboxNode`；

例如：全池还剩 `10 CPU / 40 GiB`。节点 A 的占比上限是 `8 CPU / 32 GiB`，当前余量是 `5 CPU / 30 GiB`，所以先分给 A `4 CPU / 24 GiB`。如果节点 B 的占比上限和其余量的 80% 都足够，就再分给 B `6 CPU / 16 GiB`。候选节点用完后仍有预算，也不算异常。

### 创建 Sandbox

创建 Sandbox 使用已有 `SandboxNode` 的预留，不为单个请求创建占位 Pod，也不扣减 `SandboxPool.status.allocatedResources`。

```mermaid
flowchart TD
	A["Workload Manager 收到创建请求"] --> B["筛选就绪且额度足够的 SandboxNode"]
	B --> C{"还有候选节点？"}
	C -->|"否"| D["返回无可用容量"]
	C -->|"是"| E["向候选节点的 sandbox-manager 发起创建"]
	E --> F{"本地准入通过？"}
	F -->|"资源不足，未受理"| C
	F -->|"是"| G["先占用节点额度，再启动 Sandbox"]
	G --> H["运行时确认就绪后返回实例信息"]
```

1. **选节点。** Workload Manager 按请求的 CPU 和内存筛选 `SandboxNode`：`Ready=True`、`SandboxNode.status.lastReportedAt` 未过期，且 `SandboxNode.status.allocatable - SandboxNode.status.committedResources` 两项都够。第一版候选节点随机打乱，避免出现热点节点被频繁选中的情况。
2. **节点额度检查。** Workload Manager 携带 Sandbox ID、目标 `SandboxNode` UID 和资源请求，调用该节点的 `sandbox-manager`。节点核对身份，在本地账本中原子检查并占用额度，再调用运行时创建 Sandbox。同一 ID 的重试不重复占用额度或创建。确认运行时资源已释放后，才从本地账本扣减承诺量。
3. **处理结果。** 节点明确返回资源不足且未受理时，Workload Manager 尝试下一个候选节点；候选用尽则返回无可用容量。创建结果未知时，用同一 ID 向原节点查询或重试，不跨节点重复创建。运行时确认就绪后，`sandbox-manager` 返回实例 ID 和访问地址，Workload Manager 记录实例位置后回复用户。

### SandboxNode 扩容（Day 2）

扩容是给**同一台节点**增加预留。

#### `SandboxPool.status.pendingResize`

| 字段（`SandboxPool.status.pendingResize`） | 类型 | 含义 |
| --- | --- | --- |
| `sandboxNodeRef` | `{name: string, uid: types.UID}` | 目标 `SandboxNode` 的名称和 UID。 |
| `previousResources` | `corev1.ResourceList` | 调整前的 CPU 和内存总额度。 |
| `targetResources` | `corev1.ResourceList` | 调整后的 CPU 和内存总额度，不是变化量。两项均不低于原值且至少一项增加为扩容；两项均不高于原值且至少一项减少为缩容。 |
| `phase` | 字符串（可选） | 默认继续执行；缩容被节点拒绝后，控制器先写入 `Cancelling`，再恢复原规格。重启后按该状态继续取消，不再下发缩容目标。 |

#### 扩容流程

```mermaid
flowchart TD
	A["控制器调谐 SandboxPool"] --> B{"已有 SandboxPool.status.pendingResize？"}
	B -->|"已有扩容记录，继续处理"| G
	B -->|"已有缩容记录"| M["继续缩容流程"]
	B -->|"否"| C{"节点状态未过期，且 CPU 或内存达到扩容阈值？"}
	C -->|"是"| D{"新增量符合池预算、单节点上限和物理节点余量限制？"}
	C -->|"否"| E["本轮不扩容"]
	D -->|"否"| E
	D -->|"是"| F["同一次更新：写入 SandboxPool.status.pendingResize 并增加 SandboxPool.status.allocatedResources"]
	F --> G["核对目标 SandboxNode UID，将 SandboxNode.spec.resources 设为目标额度"]
	G --> H["sandbox-manager 更新 SandboxNode.status.conditions：Resizing=True、Ready=False"]
	H --> I["更新 Static Pod 清单，由 kubelet 重建占位 Pod"]
	I --> J["等待占位 Pod 的新额度满足计账条件"]
	J --> K["更新 SandboxNode.status：写入新 allocatable，设置 Resizing=False、Ready=True"]
	K --> L["控制器根据 SandboxNode.status 确认预留生效后，清除 SandboxPool.status.pendingResize"]
```

1. **判断是否扩。** 控制器读取未过期的 `SandboxNode.status`。CPU 或内存的 `SandboxNode.status.committedResources / SandboxNode.status.allocatable` 达到扩容阈值（例如 80%）时，尝试增加一档。新增量必须同时满足全池剩余预算、单节点上限减去当前额度，以及物理节点当前剩余资源的 80%。
2. **先记账，再更新清单。** 控制器在同一次更新中写入 `SandboxPool.status.pendingResize`，并更新 `SandboxPool.status.allocatedResources`。写入成功后，核对目标 `SandboxNode` 的 UID，将 `SandboxNode.spec.resources` 设为 `SandboxPool.status.pendingResize.targetResources`。控制器重启后优先继续处理已有记录，不重复记账。`sandbox-manager` 更新 `SandboxNode.status.conditions`，设置 `Resizing=True`（`reason: ScaleUp`）和 `Ready=False`，再更新 Static Pod，由 kubelet 重建占位 Pod。
3. **更新扩容状态。** 占位 Pod 的新额度满足计账条件后，`sandbox-manager` 更新 `SandboxNode.status.allocatable`，并在 `SandboxNode.status.conditions` 中设置 `Resizing=False` 和 `Ready=True`。控制器根据目标节点的 `SandboxNode.status` 确认新预留生效后，清除 `SandboxPool.status.pendingResize`。

### SandboxNode 缩容（Day 2）

自动缩容只回收同一节点扩容增加的空闲额度，**不低于 `SandboxNode.spec.initialResources`，也不迁移或终止已有 Sandbox**。例如，首次分配 `8 CPU / 32 GiB` 后，即使还没有创建 Sandbox，也不回收；扩到 `12 CPU / 48 GiB` 后，最多缩回 `8 CPU / 32 GiB`。释放整份初始预留走单独的下线流程。

#### 新增 API 字段：`SandboxNode.spec.initialResources`

这是 `SandboxNode.spec` 的必填字段，类型为 `corev1.ResourceList`，只包含 `cpu` 和 `memory`，两项均须大于零。控制器创建 `SandboxNode` 时，在同一次请求里将首次分配的额度同时写入 `SandboxNode.spec.initialResources` 和 `SandboxNode.spec.resources`；API 校验两者在创建时相等。创建后 `SandboxNode.spec.initialResources` 不可修改，扩缩容只更新 `SandboxNode.spec.resources`，其 CPU 和内存分别不得低于初始额度。

#### 缩容流程

```mermaid
flowchart TD
	A["控制器检查 SandboxNode 状态和占用率"] --> B{"状态未过期、Ready 且 CPU 和内存持续低占用？"}
	B -->|"否"| C["本轮不缩容"]
	B -->|"是"| D{"能缩一档且 CPU 和内存均满足额度下限？"}
	D -->|"否"| C
	D -->|"是"| E["写入 SandboxPool.status.pendingResize，核对 UID 后更新 SandboxNode.spec.resources；暂不归还预算"]
	E --> F["sandbox-manager 更新 SandboxNode.status.conditions：Resizing=True、Ready=False"]
	F --> G{"目标额度覆盖本地最新承诺量？"}
	G -->|"是"| H["更新 Static Pod 清单，由 kubelet 重建占位 Pod"]
	H --> I["等待占位 Pod 的新额度满足计账条件"]
	I --> J["更新 SandboxNode.status：写入新 allocatable，设置 Resizing=False、Ready=True"]
	J --> K["控制器根据 SandboxNode.status 确认后，同次扣减 SandboxPool.status.allocatedResources 并清除 SandboxPool.status.pendingResize"]
	G -->|"否"| L["保留原清单，记录 ScaleDownRejected；占位 Pod 仍可计账时设置 Ready=True"]
	L --> M["控制器将 SandboxPool.status.pendingResize.phase 设为 Cancelling，再恢复 SandboxNode.spec.resources"]
	M --> O["恢复规格成功后，清除 SandboxPool.status.pendingResize"]
```

1. **持续低占用才缩。** 控制器检查状态未过期且 `Ready=True` 的节点。只有 CPU 和内存的 `SandboxNode.status.committedResources / SandboxNode.status.allocatable` 都持续低于缩容阈值（例如低于 60% 持续 10 分钟），才考虑缩一档；状态过期或任一项不再低于阈值时重新计时。对 CPU 和内存分别检查：目标额度应 `>= SandboxNode.spec.initialResources` 且 `>= SandboxNode.status.committedResources`。没有可缩空间就跳过。
2. **记录目标，本地复核。** 控制器写入 `SandboxPool.status.pendingResize`，核对目标 `SandboxNode` 的 UID 后更新 `SandboxNode.spec.resources`，但先不扣减 `SandboxPool.status.allocatedResources`。`sandbox-manager` 更新 `SandboxNode.status.conditions`，设置 `Resizing=True`（`reason: ScaleDown`）和 `Ready=False`，再用本地最新承诺量（包括启动中的 Sandbox）复核。
3. **按结果处理。**
	- **复核通过，缩容生效：** `sandbox-manager` 更新占位 Pod 清单。新额度满足计账条件后，`sandbox-manager` 更新 `SandboxNode.status.allocatable`，并在 `SandboxNode.status.conditions` 中设置 `Resizing=False` 和 `Ready=True`。控制器根据目标节点的 `SandboxNode.status` 确认后，在同一次更新中扣减 `SandboxPool.status.allocatedResources` 并清除 `SandboxPool.status.pendingResize`。
	- **复核不通过，取消缩容：** `sandbox-manager` 保留原清单，将 `SandboxNode.status.conditions` 中的 `Resizing` 设为 `False`（`reason: ScaleDownRejected`，`observedGeneration` 为被拒绝的 `SandboxNode.metadata.generation`）。如果占位 Pod 仍可计账，就在同一次更新中设置 `Ready=True`。同一规格版本不再重试缩容。控制器读到与当前规格版本匹配的拒绝结果后，先将 `SandboxPool.status.pendingResize.phase` 设为 `Cancelling`，再将 `SandboxNode.spec.resources` 恢复为 `SandboxPool.status.pendingResize.previousResources`。恢复规格成功后，清除 `SandboxPool.status.pendingResize`。

### 决策点

1. **扩缩容时，重建单个占位 Pod，还是增删追加占位 Pod？**

	两种方案都在扩缩容期间通过 `SandboxNode.status.conditions` 设置 `Ready=False`，由 Workload Manager 跳过该节点。

	| 方案 | 优点 | 缺点 |
	| --- | --- | --- |
	| **重建单个占位 Static Pod**：修改清单中的 `requests`，由 kubelet 重建，不是原地 resize。 | 每节点只需维护一份清单和一个 Pod；扩缩容可以直接设置目标额度，不受既有档位限制。 | 每次调整都要重建整个占位 Pod。Mirror Pod 替换期间，调度器可能暂时看不到原有预留。 |
	| **增删追加占位 Static Pod**：保留基础 Pod，扩容新增追加 Pod，缩容删除追加 Pod。 | 不重建基础 Pod，避免扩缩容本身造成基础预留的可见性缺口。 | 多占 Pod 名额；节点侧要跟踪各 Pod 的额度和状态。缩容只能按追加 Pod 的额度回收，不能任意指定目标值。 |

2. **占位 Pod 使用普通 `pause` 容器，还是专用运行时 shim？**

	| 方案 | 优点 | 缺点 |
	| --- | --- | --- |
	| **`pause` 容器**：沿用节点默认运行时，仅启动一个空闲 `pause` 容器。 | 无需修改或重启 `containerd`，对节点运行时零侵入，开箱即用。 | 仍存在容器进程及 Pod 网络相关开销（配 `hostNetwork: true` 可减少网络开销）。 |
	| **专用运行时 shim**：注册独立 runtime handler，仅在内存中响应容器生命周期，不启动工作负载进程。 | 省去工作负载进程开销，可将占位 Pod 尽量简化为纯计账载体；不改默认 runtime，普通 Pod 不受影响。 | 需在节点分发 shim 二进制、修改 `containerd` 的 `config.toml` 并重启 `containerd` 生效。重启虽不中断存量容器，但重启瞬间 CRI 短暂不可用，存量集群改造有运维风险，通常需在节点初始化阶段预配 |













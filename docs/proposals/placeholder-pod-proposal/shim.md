# 占位 Pod 专用 Shim PoC 记录

## 1. PoC 目标

验证以下链路在 Kubernetes + containerd 环境中是否可行：

1. Static Pod 配置 `runtimeClassName` 后，kubelet 与 containerd 能否路由到自定义 shim v2。
2. 专用 shim 仅在内存中响应容器生命周期、不启动工作负载进程时，Mirror Pod 能否正常发布并进入 `Running/Ready`。
3. 默认调度器是否将占位 Pod 的 `requests` 计入节点已分配资源。
4. 实测首次创建、Mirror Pod 误删补建、修改清单重建（扩缩容）和删除清理的耗时与进程残留情况。

## 2. 测试环境

- **集群**：kind 单节点 `dev-control-plane`（`~/.kube/dev.config`）
- **版本**：Kubernetes `v1.37.0`，`containerd://2.3.4`，`amd64`
- **节点容量**：`4 CPU / 15.4 GiB`（测试前已分配 `1350m CPU / 802Mi`）

## 3. PoC 实现与部署

### 3.1 专用 shim（`containerd-shim-placeholder-v2`）

- 基于 `github.com/containerd/containerd/v2`（`v2.0.5`）编写最小 shim v2（静态编译，约 12 MiB）。
- 注册 `runtimeName = "io.containerd.placeholder.v2"`，通过 `io.kubernetes.cri.sandbox-id` 分组，使单个占位 Pod 的 sandbox 和容器共用同一个 shim 进程。
- TTRPC `TaskService`（v3）仅在内存中维护容器状态机（`Create` / `Start` / `State` / `Kill` / `Wait` / `Delete` / `Shutdown` / `Connect` / `Pids`），按规范发布 `TaskCreate` / `TaskStart` / `TaskExit` / `TaskDelete` 事件，**不调用 `runc`，不挂载 rootfs，不启动任何工作负载进程**。

### 3.2 节点注册

1. 将二进制放到节点 `/usr/local/bin/containerd-shim-placeholder-v2`。
2. 备份 `/etc/containerd/config.toml` 后追加独立 runtime handler（不改 `default_runtime_name`）：

   ```toml
   [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.placeholder]
     runtime_type = "io.containerd.placeholder.v2"
   ```

3. 重启 `containerd`（耗时 **536 ms**），通过 `crictl info` 确认 `placeholder` handler 注册成功，存量 Pod 未中断。
4. 创建集群级 `RuntimeClass`：

   ```yaml
   apiVersion: node.k8s.io/v1
   kind: RuntimeClass
   metadata:
     name: placeholder
   handler: placeholder
   ```

### 3.3 占位 Static Pod 清单

写入 `/etc/kubernetes/manifests/placeholder-poc.yaml`，跳过独立 Pod 网络与 ServiceAccount 挂载，镜像直接复用节点已有的 `registry.k8s.io/pause:3.10`（避免拉取镜像）：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: placeholder-poc
  namespace: default
  labels:
    app: placeholder-poc
spec:
  runtimeClassName: placeholder
  hostNetwork: true
  automountServiceAccountToken: false
  containers:
    - name: placeholder
      image: registry.k8s.io/pause:3.10
      imagePullPolicy: IfNotPresent
      resources:
        requests:
          cpu: "1"
          memory: "2Gi"
```

## 4. 验证结果

| 验证项 | 操作 | 实测结果 |
| --- | --- | --- |
| **containerd 重启** | 追加 runtime 配置并执行 `systemctl restart containerd` | 耗时 **536 ms**；存量容器正常，普通 Pod 仍走默认 `runc`。 |
| **首次创建占位 Pod** | 写入 `1 CPU / 2Gi` Static Pod 清单 | **121 ms** Mirror Pod 出现在 API（`Pending`，已绑定节点）；**382 ms** 变为 `Running / Ready=True`。 |
| **进程与开销** | 节点内检查 `ps`、`crictl pods/ps`、`describe pod` | 仅 1 个 `containerd-shim-placeholder-v2` 进程（RSS 约 **12 MiB**），无工作负载子进程；IP 为宿主机 IP（无独立网络/CNI），`Volumes/Mounts` 为空。 |
| **默认调度器计账** | 检查节点 `Allocated resources`，并创建请求 `2 CPU` 的普通 Pod | 节点已分配资源由 `1350m / 802Mi` 变为 `2350m / 2850Mi`；`2 CPU` 普通 Pod 被默认调度器拒绝（`Pending`，`Insufficient cpu`）。 |
| **Mirror Pod 误删恢复** | `kubectl delete pod placeholder-poc-dev-control-plane` | **564 ms** 后 kubelet 补建新 UID 的 Mirror Pod；本地 shim PID 不变，说明本地占位未重启。 |
| **修改清单扩容重建** | 修改清单为 `2 CPU / 4Gi` | **11.2 s** 后新 Mirror Pod 变为 `2 CPU / 4Gi` 且 `Running / Ready=True`；旧 shim 干净退出，新 shim 接管（RSS ~11.8 MiB），节点已分配 CPU 更新为 `3350m`。 |
| **删除清单清理** | 移除 `/etc/kubernetes/manifests/placeholder-poc.yaml` | **1.6 s** 后 Mirror Pod 移除，shim 自动 `Shutdown` 退出，节点无残留进程。 |
| **本地准入防冲突（误删 Mirror Pod）** | 占位 `2 CPU`（节点已用 `3350m/4000m`），提交 `1500m` Pending 普通 Pod，再删 Mirror Pod | 调度器在 Mirror Pod 缺失窗口内把 `1500m` Pod 调度到了该节点，但 **kubelet 本地准入立即拒绝**（`Failed / OutOfcpu`，`used: 3350, capacity: 4000`），资源未被抢占。 |
| **本地准入防冲突（修改清单重建）** | 占位 `2 CPU` 时提交 `1500m` Pending 普通 Pod，将清单改为 `2500m` 触发重建 | 重建窗口内调度器同样把 `1500m` Pod 调度到了该节点，但 **kubelet 本地准入仍拒绝**（`Failed / OutOfcpu`，`used: 3850, capacity: 4000`），新占位 Pod 正常就绪，资源未被抢占。 |

## 5. 结论与观察

1. **链路可行**：Kubernetes v1.37 + containerd 2.3.4 下，Static Pod 使用 `runtimeClassName` 路由到自定义 shim v2 完全可用，不依赖 `runc`，无工作负载进程，且默认调度器正常计账。
2. **首次创建很快，但修改清单重建耗时较长**：首次创建约 `0.4 s`；原地覆盖 Static Pod 清单触发重建耗时约 `11.2 s`（受 kubelet 静态 Pod 文件同步与旧 Pod 清理节奏影响），与之前讨论的“单 Pod 重建存在调度器可见性窗口”一致。
3. **kubelet 本地准入能兜底防抢占，但会产生误调度拒绝**：实测无论删除 Mirror Pod 还是修改 Static Pod 清单重建，Mirror Pod 短暂消失期间**默认调度器确实会把等待中的普通 Pod 调度到该节点**，但 kubelet 本地仍计入了 Static Pod 的资源，会直接以 `OutOfcpu` 拒绝该 Pod，不会让其真正启动占用资源。副作用是裸 Pod 会直接变为 `Failed`（控制器托管的 Pod 则会由控制器重建重试）。
4. **运维边界不变**：启用专用 shim 仍需分发二进制、改 `config.toml` 并重启 `containerd`，适合节点初始化阶段预配。
5. **后续若落地需补测**：真实物理机环境下的 cgroup/监控（cAdvisor/kubelet stats）兼容性，以及 `containerd` 再次重启后 shim 重连（`Connect`）行为。

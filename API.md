# Sandbox Manager API 文档

## 1. 调用方式

`sandbox-manager` 以 DaemonSet 形式运行在各个节点上，HTTP API 默认监听端口为 `8090`（可通过 `--api-bind-address` 配置），并通过 `NodePort` Service 对外暴露（默认 `nodePort: 30090`，且配置 `externalTrafficPolicy: Local` 以保证发往目标节点 IP 的请求固定落到该节点本机的 `sandbox-manager` 实例）。

调用地址格式为：

```text
http://<NodeIP>:<NodePort>
```

其中 `<NodeIP>` 由 `sandbox-manager` 自动从物理 `Node` 对象采集（优先取 IPv4 `InternalIP`）并写入对应 `SandboxNode` 的 `status.nodeIP` 字段。

### 获取节点地址示例

```bash
# 查看所有 SandboxNode 及其 NodeIP
kubectl get sandboxnode

# 获取指定节点的 NodeIP
NODE_IP=$(kubectl get sandboxnode <node-name> -o jsonpath='{.status.nodeIP}')
echo "http://${NODE_IP}:30090"
```

---

## 2. 接口列表

### 2.1 健康检查

- **Endpoint：** `GET /healthz`
- **成功响应（`200 OK`）：**

```json
{
  "status": "ok"
}
```

---

### 2.2 创建 Sandbox

- **Endpoint：** `POST /v1/sandboxes`
- **Content-Type：** `application/json`

接口会依次执行：本地剩余配额准入检查（基于 `SandboxNode.status.allocatable` 与本地已记账额度）→ 从 `/var/lib/sandbox-pool/sandbox-net-state.json` 分配空闲 TAP 槽位 → 写入 Kata DAN 配置 → 调用宿主机 containerd（`agentcube` namespace）拉起 Kata + Cloud Hypervisor MicroVM → 轮询沙箱 `49983` 端口 `/health` 直到就绪 → 更新状态文件为 `ready` 后返回。任意步骤失败会自动清理容器、DAN 配置并归还 TAP 槽位与配额。

#### Request Body

所有字段均为可选（传 `{}` 时全部使用默认值）：

| 字段 | 类型 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- | --- |
| `sandboxId` | `string` | 否 | `sb-<8位UUID>` | 沙箱唯一标识（同时用作 containerd 容器名、DAN 文件名及 cgroup 子目录名） |
| `image` | `string` | 否 | `docker.io/library/envd-demo:6633-arm64`（可通过 `--default-sandbox-image` 配置） | 容器镜像名（需已存在于宿主机 containerd 的 `agentcube` namespace 中） |
| `cpus` | `float64` | 否 | `1` | 分配给沙箱的 vCPU 数（支持小数，如 `0.5`，必须 `> 0`） |
| `memory` | `string` | 否 | `"512Mi"` | 分配给沙箱的内存大小，Kubernetes Quantity 格式（如 `"512Mi"`、`"1Gi"`） |

#### Response（`200 OK`）

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `sandboxId` | `string` | 创建成功的沙箱 ID |
| `status` | `string` | 沙箱状态，就绪后返回 `"ready"` |
| `entrypoint` | `string` | 所在物理节点的 IP（`SandboxNode.status.nodeIP`），后续沙箱访问经由节点 proxy 通过该 IP 接入 |

```json
{
  "sandboxId": "sb-demo-1",
  "status": "ready",
  "entrypoint": "10.0.2.15"
}
```

#### 错误响应

错误响应体统一为 `{"error": "<message>"}`：

| HTTP 状态码 | 说明 |
| --- | --- |
| `400 Bad Request` | 请求体 JSON 解析失败，或 `cpus` / `memory` 参数非法 |
| `409 Conflict` | 节点剩余配额不足、无空闲 TAP 槽位，或 `sandboxId` 已存在 |
| `503 Service Unavailable` | 本节点 `SandboxNode` 占位配额尚未 Ready |
| `500 Internal Server Error` | containerd 创建/启动失败或 `49983` 健康检查超时 |

#### 调用示例

```bash
NODE_IP=$(kubectl get sandboxnode <node-name> -o jsonpath='{.status.nodeIP}')

curl -X POST "http://${NODE_IP}:30090/v1/sandboxes" \
  -H "Content-Type: application/json" \
  -d '{
    "sandboxId": "sb-demo-1",
    "image": "docker.io/library/envd-demo:6633-arm64",
    "cpus": 0.5,
    "memory": "512Mi"
  }'
```

---

### 2.3 删除 Sandbox

- **Endpoint：** `DELETE /v1/sandboxes/{sandboxId}`

接口会向目标沙箱的 containerd task 发送 `SIGKILL` 并清理 task、container、snapshot 与 Kata DAN 配置文件，随后在 `/var/lib/sandbox-pool/sandbox-net-state.json` 中释放对应的 TAP 槽位并扣减本节点的资源记账。

#### Path Parameters

| 参数 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `sandboxId` | `string` | 是 | 要删除的沙箱 ID |

#### Response（`200 OK`）

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `sandboxId` | `string` | 已删除的沙箱 ID |
| `status` | `string` | 固定返回 `"deleted"` |

```json
{
  "sandboxId": "sb-demo-1",
  "status": "deleted"
}
```

#### 错误响应

错误响应体统一为 `{"error": "<message>"}`：

| HTTP 状态码 | 说明 |
| --- | --- |
| `400 Bad Request` | `sandboxId` 为空 |
| `404 Not Found` | containerd 和网络状态文件中均未找到该 `sandboxId` |
| `500 Internal Server Error` | containerd 销毁失败或网络状态文件更新失败 |

#### 调用示例

```bash
NODE_IP=$(kubectl get sandboxnode <node-name> -o jsonpath='{.status.nodeIP}')

curl -X DELETE "http://${NODE_IP}:30090/v1/sandboxes/sb-demo-1"
```

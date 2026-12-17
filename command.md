创建sandbox
```bash
curl -X POST "http://10.0.2.15:30090/v1/sandboxes" \
  -H "Content-Type: application/json" \
  -d '{
    "sandboxId": "sb-demo-1",
    "image": "docker.io/library/envd-demo:6633-arm64",
    "cpus": 0.2,
    "memory": "200Mi"
  }'
```

删除sandbox
```bash
curl -X DELETE "http://10.0.2.15:30090/v1/sandboxes/sb-demo-1"
```

list 已有的sandbox
```bash
# 查看 containerd 中运行的 sandbox
sudo ctr -n agentcube tasks ls
sudo ctr -n agentcube containers ls

# 查看 TAP 网络池与 sandbox 状态文件
cat /var/lib/sandbox-pool/sandbox-net-state.json

# 查看 SandboxNode 资源配额与已记账额度
sudo k3s kubectl get sandboxnode kata-poc -o jsonpath='allocatable={.status.allocatable} committed={.status.committedResources}{"\n"}'
```

通过proxy访问sandbox
```bash
curl -i   -H "X-Sandbox-Id: sb-demo-1"   -H "X-Sandbox-Port: 49983"   http://10.0.2.15:10443/health
```
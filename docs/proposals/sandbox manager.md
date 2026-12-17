# Kata + Cloud Hypervisor 单容器 MicroVM PoC 记录

## 1. PoC 目标

在不创建 Kubernetes Pod（绕过 API Server / kubelet Pod 链路）的前提下，验证节点侧直接通过 `containerd`（独立 namespace）+ `Kata Containers` + `Cloud Hypervisor` 拉起、接入独立网络（预建 TAP 池 + Kata DAN）、执行命令并清理**单容器 MicroVM 沙箱**的完整链路。

## 2. 实验环境

宿主机为无 `/dev/kvm` 的 Linux `amd64` 开发机，采用**两层虚拟化**方式做功能验证（参考 `cluster-lab.md` 的 QEMU TCG 方案）：

- **外层实验节点：** `qemu-system-aarch64`（`-machine virt,virtualization=on,gic-version=3 -cpu cortex-a72 -accel tcg,thread=multi -smp 4 -m 4096`）启动 Debian 13 generic ARM64 cloud image（内核 `6.12.121+deb13-arm64`），节点内成功暴露 `/dev/kvm`。
- **节点运行时：**
  - `containerd 1.7.24`（Debian 13 仓库安装）
  - `Kata Containers 4.4.0` ARM64 静态包（`kata-static-4.4.0-arm64.tar.zst`，Rust 版 `runtime-rs` shim）
  - `cloud-hypervisor v54.1` + `virtiofsd` + Guest Kernel `6.18.62` + `kata-containers.img`（`erofs`）

> 注：外层为跨架构 QEMU TCG 纯软件模拟，仅用于功能验证，启动耗时不代表物理机 KVM 性能。

## 3. 关键配置

1. 将 `/opt/kata/runtime-rs/bin/containerd-shim-kata-v2` 软链到 `/usr/local/bin/containerd-shim-kata-v2`。
2. 创建 `/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-clh-runtime-rs.toml`：
   - `[runtime]` 中设置 `name = "virt_container"`、`hypervisor_name = "clh"`、`agent_name = "kata"`、`static_sandbox_resource_mgmt = true`、`sandbox_cgroup_only = true`。
   - `[hypervisor.clh]` 中设置 `path = "/opt/kata/bin/cloud-hypervisor"`、`kernel = "/opt/kata/share/kata-containers/vmlinux.container"`、`image = "/opt/kata/share/kata-containers/kata-containers.img"`、`rootfs_type = "erofs"`、`shared_fs = "virtio-fs"`。
   - **踩坑记录：** `runtime-rs` 不接受 `virtio-blk`，`vm_rootfs_driver` 与 `block_device_driver` 必须配置为 **`virtio-blk-pci`**（否则报 `virtio-blk is unsupported block device type`）。
   - 静态资源底座配置：`overhead_vcpus = 0.0`、`overhead_memory = 128`（MiB）。
   - TCG 环境下 Guest 启动较慢，将 `[agent.kata]` 的 `reconnect_timeout_ms` 调大到 `60000`、`create_container_timeout` 调大到 `120`。

## 4. 验证结果

在独立 containerd namespace `agentcube` 下（与 kubelet 的 `k8s.io` 隔离），不传 `io.kubernetes.cri.container-type` annotation（Kata 自动按 `SingleContainer` 模式启动，无 pause 容器）：

| 验证项 | 命令 / 操作 | 实测结果 |
| --- | --- | --- |
| **拉起单容器 MicroVM** | `ctr -n agentcube run --rm --runtime io.containerd.kata.v2 --runtime-config-path .../configuration-clh-runtime-rs.toml --cpus 1 --memory-limit 536870912 docker.io/library/alpine:latest kata-clh-poc sh -c "uname -a; nproc; free -m"` | 成功。Guest 内核为 **`6.18.62`**（宿主机为 `6.12.121+deb13-arm64`），`nproc = 1`，可用总内存 **`606 MiB`**（`512 MiB` 业务 + `128 MiB` `overhead_memory` = `640 MiB` 扣除内核保留）。 |
| **后台常驻与进程树** | `ctr -n agentcube run -d ... sb-poc-1 sleep 300` | 成功。`ctr -n agentcube tasks ls` 显示 `RUNNING`；宿主机进程树为 1 个 `containerd-shim-kata-v2` + `virtiofsd` + 1 个 `cloud-hypervisor`（无 pause 容器）。 |
| **运行中 Exec** | `ctr -n agentcube tasks exec --exec-id e1 sb-poc-1 sh -c "uname -r && nproc"` | 成功返回 `6.18.62` 和 `1`。 |
| **销毁与清理** | `tasks kill -s SIGKILL` → `tasks rm` → `containers rm` | 成功。`containerd-shim-kata-v2`、`virtiofsd`、`cloud-hypervisor` 全部干净退出，无残留进程，对应的 cgroup 子目录也被自动删除。 |
| **Cgroup 落位检查** | 启动时传 `--cgroup /agentcube-sandboxes.slice/sb-poc-3`，读取该 cgroup 的 `cgroup.procs` 与 `memory.current` | **成功。** `containerd-shim-kata-v2`、`virtiofsd` 和 `cloud-hypervisor` **全部落入** `0::/agentcube-sandboxes.slice/sb-poc-3`（与 `kubepods.slice` 平级），`memory.current` 正常计账（实测 ~126 MiB），销毁后该子目录被自动清理。 |
| **网络接入（预建 TAP + Kata DAN）** | 用 `init-net.sh`（`TAP_COUNT=4`）创建 `sandbox-bridge`（`10.200.0.1/24`）及 `tap-0`~`tap-3`；在 `/run/kata-containers/dans/sb-net-poc.json` 写入 `host-tap`（`tap-0` / `10.200.0.10/24` / `02:42:ac:c8:00:0a`），以 `--net-host` 启动 `sb-net-poc` 并在 VM 内监听 `8080` | **成功。** VM 内 `eth0` 自动配好 `10.200.0.10/24` 与默认路由 `10.200.0.1`；VM 内 `ping 10.200.0.1` 0 丢包；宿主机 `ping 10.200.0.10` 0 丢包且 `curl http://10.200.0.10:8080/` 返回 `hello-from-microvm`；VM 内 `nc -zv 1.1.1.1 443` 外网出向连通；销毁后 `tap-0` 保留在网桥中可继续复用。 |

## 5. 阶段性结论与后续待验证项

1. **核心链路已跑通：** 无需 K8s Pod、无需 CRI，直接通过 `containerd` 独立 `agentcube` namespace + `io.containerd.kata.v2`（`runtime-rs`）+ `Cloud Hypervisor` 拉起单容器 MicroVM、精确按 `--cpus` / `--memory-limit` 静态分配 vCPU/内存、落入独立 `agentcube-sandboxes.slice`、通过预建 TAP + Kata DAN 完成双向/出向网络打通、执行命令以及干净回收均已实测通过。
2. **发现并记录的工程注意点：**
   - `kata-static-4.4.0-arm64.tar.zst` 内置的是 Rust 版 `runtime-rs` shim（已编译进 `CloudHypervisor` 驱动并自带 `cloud-hypervisor` 二进制），但由于上游 `src/runtime-rs/arch/aarch64-options.mk` 未设置 `CLHCMD`，**ARM64 官方包未生成 `configuration-clh-runtime-rs.toml`**（`x86_64` 包默认自带），在 ARM64 节点上需自行生成该配置，且块设备驱动需写 `virtio-blk-pci`（不兼容 Go 版的 `virtio-blk`）。
   - 开启 `sandbox_cgroup_only = true` 并传入 `--cgroup /agentcube-sandboxes.slice/<sandbox-id>`（cgroupfs 路径）后，Kata 会把 shim、`virtiofsd` 和 `cloud-hypervisor` 统一放入该子 cgroup，且子 cgroup 的 `memory.max` 为 `max`（不额外加宿主机硬上限，便于在父级 `agentcube-sandboxes.slice` 统一配置 `cpu.weight` / `memory.min` 隔离）。
   - **Kata DAN（`host-tap`）生效前提：** `[runtime]` 需配置 `dan_conf = "/run/kata-containers/dans"`，且启动容器时**不能**让 Kata 新建空 netns（`ctr` 需传 `--net-host`，Go SDK 则在 OCI Spec 中省略空 `network` namespace），否则 Kata 会因 `network_created = true` 提前跳过 DAN 配置加载。加 `--net-host` 仅让 Kata 在宿主机 netns 查找并挂载 `tap-*`，不会把宿主机网络暴露进 VM（VM 内仅可见 `lo` 与 `eth0`）。
3. **后续待验证：**
   - 多沙箱并发分配不同 TAP slot 及回收复用；
   - 与占位 Pod / `sandbox-manager` 结合（本地端口代理或跨节点路由接入 AgentCube Router）；
   - 在有真实硬件 KVM 的节点上测试冷启动延迟与并发密度。

#!/usr/bin/env bash
set -euo pipefail

# ================= 可调整参数 =================
BRIDGE_NAME="sandbox-bridge"
TAP_COUNT=10
TAP_PREFIX="tap-"
SUBNET_PREFIX="10.200.0"          # 网段: 10.200.0.0/24
BRIDGE_IP="${SUBNET_PREFIX}.1/24" # 网关 IP: 10.200.0.1
VM_IP_START=10                    # 虚拟机 IP 从 10.200.0.10 开始分配
MAC_PREFIX="02:42:ac:c8:00"       # 本地管理 MAC 前缀
STATE_FILE="${1:-/var/lib/sandbox-pool/sandbox-net-state.json}"
FIREWALL_BACKEND="${FIREWALL_BACKEND:-auto}" # auto | iptables | nftables
# ==============================================

if [[ "$(id -u)" -ne 0 ]]; then
  echo "错误：请使用 root 权限运行此脚本（例如 sudo $0）。" >&2
  exit 1
fi

# 1. 开启 IPv4 转发
sysctl -w net.ipv4.ip_forward=1 >/dev/null

# 2. 创建或重建 Bridge
if ip link show "$BRIDGE_NAME" >/dev/null 2>&1; then
  echo "检测到已存在网桥 $BRIDGE_NAME，先清理旧设备..."
  ip link set "$BRIDGE_NAME" down || true
  ip link del "$BRIDGE_NAME" || true
fi

ip link add name "$BRIDGE_NAME" type bridge
ip addr add "$BRIDGE_IP" dev "$BRIDGE_NAME"
ip link set "$BRIDGE_NAME" up
echo "已创建网桥: $BRIDGE_NAME ($BRIDGE_IP)"

# 3. 批量创建 TAP 设备并加入 Bridge
CURRENT_USER="${SUDO_USER:-root}"
for ((i = 0; i < TAP_COUNT; i++)); do
  tap_name="${TAP_PREFIX}${i}"
  if ip link show "$tap_name" >/dev/null 2>&1; then
    ip link set "$tap_name" down || true
    ip tuntap del dev "$tap_name" mode tap || true
  fi
  ip tuntap add dev "$tap_name" mode tap user "$CURRENT_USER"
  ip link set "$tap_name" master "$BRIDGE_NAME"
  ip link set "$tap_name" up
done
echo "已创建并接入 ${TAP_COUNT} 个 TAP 设备 (${TAP_PREFIX}0 ~ ${TAP_PREFIX}$((TAP_COUNT - 1)))"

# 4. 自动检测并配置 iptables / nftables 规则
detect_backend() {
  if [[ "$FIREWALL_BACKEND" != "auto" ]]; then
    echo "$FIREWALL_BACKEND"
    return
  fi
  if command -v nft >/dev/null 2>&1 && nft list tables >/dev/null 2>&1; then
    echo "nftables"
  elif command -v iptables >/dev/null 2>&1; then
    echo "iptables"
  else
    echo "none"
  fi
}

BACKEND="$(detect_backend)"
OUT_IF="$(ip -4 route show default | awk '{print $5; exit}')"
CIDR="${SUBNET_PREFIX}.0/24"

if [[ "$BACKEND" == "nftables" ]]; then
  echo "使用 nftables 配置转发与 NAT..."
  nft delete table inet sandbox_net 2>/dev/null || true
  nft add table inet sandbox_net
  nft add chain inet sandbox_net forward '{ type filter hook forward priority filter; policy accept; }'
  nft add rule inet sandbox_net forward iifname "$BRIDGE_NAME" accept
  nft add rule inet sandbox_net forward oifname "$BRIDGE_NAME" ct state established,related accept

  nft add table ip sandbox_nat 2>/dev/null || true
  nft add chain ip sandbox_nat postrouting '{ type nat hook postrouting priority srcnat; policy accept; }'
  if [[ -n "$OUT_IF" ]]; then
    nft add rule ip sandbox_nat postrouting ip saddr "$CIDR" oifname "$OUT_IF" counter masquerade
  else
    nft add rule ip sandbox_nat postrouting ip saddr "$CIDR" counter masquerade
  fi
elif [[ "$BACKEND" == "iptables" ]]; then
  echo "使用 iptables 配置转发与 NAT..."
  # 清理可能存在的同参数旧规则（避免重复）
  while iptables -C FORWARD -i "$BRIDGE_NAME" -j ACCEPT 2>/dev/null; do
    iptables -D FORWARD -i "$BRIDGE_NAME" -j ACCEPT
  done
  while iptables -C FORWARD -o "$BRIDGE_NAME" -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT 2>/dev/null; do
    iptables -D FORWARD -o "$BRIDGE_NAME" -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
  done
  while iptables -t nat -C POSTROUTING -s "$CIDR" -j MASQUERADE 2>/dev/null; do
    iptables -t nat -D POSTROUTING -s "$CIDR" -j MASQUERADE
  done

  iptables -I FORWARD 1 -i "$BRIDGE_NAME" -j ACCEPT
  iptables -I FORWARD 2 -o "$BRIDGE_NAME" -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
  if [[ -n "$OUT_IF" ]]; then
    iptables -t nat -A POSTROUTING -s "$CIDR" -o "$OUT_IF" -j MASQUERADE
  else
    iptables -t nat -A POSTROUTING -s "$CIDR" -j MASQUERADE
  fi
else
  echo "警告：未检测到可用的 nftables 或 iptables，跳过防火墙规则配置。" >&2
fi

# 5. 生成 sandbox-net-state.json
python3 - "$STATE_FILE" "$TAP_COUNT" "$TAP_PREFIX" "$SUBNET_PREFIX" "$VM_IP_START" "$MAC_PREFIX" "$BRIDGE_NAME" "$BRIDGE_IP" "$BACKEND" <<'PY'
import json
import os
import sys

state_file = sys.argv[1]
tap_count = int(sys.argv[2])
tap_prefix = sys.argv[3]
subnet_prefix = sys.argv[4]
vm_ip_start = int(sys.argv[5])
mac_prefix = sys.argv[6]
bridge_name = sys.argv[7]
bridge_ip = sys.argv[8]
backend = sys.argv[9]

slots = []
for slot in range(tap_count):
    tapname = f"{tap_prefix}{slot}"
    vm_ip = f"{subnet_prefix}.{vm_ip_start + slot}"
    mac = f"{mac_prefix}:{vm_ip_start + slot:02x}"
    slots.append({
        "slot": slot,
        "tapname": tapname,
        "VMIP": vm_ip,
        "MAC": mac,
        "sandboxid": "",
        "status": "",
        "createdat": "",
        "updatedat": "",
        "lastheartbeat": ""
    })

payload = {
    "bridge": bridge_name,
    "gateway": bridge_ip.split("/")[0],
    "firewall": backend,
    "slots": slots
}

parent_dir = os.path.dirname(os.path.abspath(state_file))
if parent_dir:
    os.makedirs(parent_dir, exist_ok=True)

with open(state_file, "w", encoding="utf-8") as f:
    json.dump(payload, f, indent=2, ensure_ascii=False)

print(f"状态文件已写入: {state_file}")
PY
#!/bin/bash
# start_monitors.sh
# Script to manage background health, resource, and block hash monitors
# Supports running locally or distributed across all cluster nodes.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Each independent chain gets its own config, logs and PID files. The root
# monitor keeps the historical paths for backward compatibility.
MONITOR_NAMESPACE="${MONITOR_NAMESPACE:-root}"
NO_VOTE_MONITOR="${NO_VOTE_MONITOR:-false}"
CUSTOM_RPC_JSON_PATH="${RPC_JSON_PATH:-}"

for ((arg_index=1; arg_index<=$#; arg_index++)); do
    arg_value="${!arg_index}"
    if [ "$arg_value" = "--namespace" ]; then
        next_index=$((arg_index + 1))
        MONITOR_NAMESPACE="${!next_index:-root}"
    elif [[ "$arg_value" == --namespace=* ]]; then
        MONITOR_NAMESPACE="${arg_value#--namespace=}"
    elif [ "$arg_value" = "--no-vote" ] || [ "$arg_value" = "--no-votes" ] || [ "$arg_value" = "--skip-vote" ] || [ "$arg_value" = "--raft" ]; then
        NO_VOTE_MONITOR="true"
    elif [ "$arg_value" = "--config" ] || [ "$arg_value" = "--rpc-nodes-file" ]; then
        next_index=$((arg_index + 1))
        CUSTOM_RPC_JSON_PATH="${!next_index}"
    elif [[ "$arg_value" == --config=* ]]; then
        CUSTOM_RPC_JSON_PATH="${arg_value#--config=}"
    elif [[ "$arg_value" == --rpc-nodes-file=* ]]; then
        CUSTOM_RPC_JSON_PATH="${arg_value#--rpc-nodes-file=}"
    fi
done
export NO_VOTE_MONITOR
MONITOR_NAMESPACE="$(printf '%s' "$MONITOR_NAMESPACE" | tr -cd 'A-Za-z0-9_.-')"
MONITOR_NAMESPACE="${MONITOR_NAMESPACE:-root}"
MONITOR_PID_DIR="/tmp/metanode-monitors-${MONITOR_NAMESPACE}"
mkdir -p "$MONITOR_PID_DIR"

# Helper functions to locate inventory and parser
get_inv_path() {
    if [ -n "${MONITOR_INVENTORY:-}" ] && [ -f "$MONITOR_INVENTORY" ]; then
        echo "$MONITOR_INVENTORY"
        return
    fi
    if [ -f "${SCRIPT_DIR}/../inventory.yml" ]; then
        echo "${SCRIPT_DIR}/../inventory.yml"
    elif [ -f "${SCRIPT_DIR}/inventory.yml" ]; then
        echo "${SCRIPT_DIR}/inventory.yml"
    fi
}

get_parse_py() {
    if [ -n "${MONITOR_INVENTORY:-}" ]; then
        local inv_dir
        inv_dir="$(dirname "$MONITOR_INVENTORY")"
        if [ -f "${inv_dir}/scripts/parse_inventory.py" ]; then
            echo "${inv_dir}/scripts/parse_inventory.py"
            return
        elif [ -f "${inv_dir}/parse_inventory.py" ]; then
            echo "${inv_dir}/parse_inventory.py"
            return
        fi
    fi
    if [ -f "${SCRIPT_DIR}/../parse_inventory.py" ]; then
        echo "${SCRIPT_DIR}/../parse_inventory.py"
    elif [ -f "${SCRIPT_DIR}/parse_inventory.py" ]; then
        echo "${SCRIPT_DIR}/parse_inventory.py"
    fi
}

# Load environment variables from .env if exists
load_env_file() {
    local env_file="$1"
    if [ -f "$env_file" ]; then
        while IFS= read -r line || [ -n "$line" ]; do
            if [[ "$line" =~ ^[[:space:]]*# ]] || [[ -z "$line" ]]; then
                continue
            fi
            if [[ "$line" =~ = ]]; then
                local key=$(echo "${line%%=*}" | xargs)
                local val=$(echo "${line#*=}" | xargs)
                val="${val%\"}"
                val="${val#\"}"
                val="${val%\'}"
                val="${val#\'}"
                export "$key"="$val"
            fi
        done < "$env_file"
    fi
}

# Auto load configuration
load_env_file "${SCRIPT_DIR}/.env"
load_env_file "${SCRIPT_DIR}/../.env"
load_env_file "${SCRIPT_DIR}/../../.env"

TELEGRAM_BOT_TOKEN="${TELEGRAM_BOT_TOKEN:-""}"
TELEGRAM_CHAT_ID="${TELEGRAM_CHAT_ID:-"-1003867050625"}"

# Tự động lấy token từ inventory.yml nếu có
INV_PATH=$(get_inv_path)
PARSE_PY=$(get_parse_py)

if [ -n "$INV_PATH" ]; then
    BOT_TOKEN=$(grep -E '^\s*(telegram_bot_token|bot_token):' "$INV_PATH" 2>/dev/null | head -n 1 | awk '{gsub(/["\047]/, ""); print $2}' || true)
    CHAT_ID=$(grep -E '^\s*(telegram_chat_id|chat_id):' "$INV_PATH" 2>/dev/null | head -n 1 | awk '{gsub(/["\047]/, ""); print $2}' || true)
    if [ -n "$BOT_TOKEN" ]; then export TELEGRAM_BOT_TOKEN="$BOT_TOKEN"; fi
    if [ -n "$CHAT_ID" ]; then export TELEGRAM_CHAT_ID="$CHAT_ID"; fi
fi
export TELEGRAM_BOT_TOKEN
export TELEGRAM_CHAT_ID
if [ -n "$CUSTOM_RPC_JSON_PATH" ]; then
    RPC_JSON_PATH="$CUSTOM_RPC_JSON_PATH"
elif [ -z "${RPC_JSON_PATH:-}" ]; then
    if [ "$MONITOR_NAMESPACE" = "root" ]; then
        RPC_JSON_PATH="/tmp/rpc_nodes.json"
    else
        RPC_JSON_PATH="/tmp/rpc_nodes.${MONITOR_NAMESPACE}.json"
    fi
fi

# Chain-stall probe transaction key (2026-09-08, see send_stall_probe_tx() below). Same
# fallback pattern as deploy/systemd/start_relayer_daemon.sh's RELAYER_KEY: env var first, then
# an inventory.yml override, then... see below.
#
# 2026-09-08 FOLLOW-UP: the original last-resort fallback here (dev_accounts.json's "Sender A0")
# turned out to have NO BLS public key registered on a real CI cluster's genesis -- every probe
# attempt failed at submission ("failed to build MetaTx: account ... has no BLS public key
# registered on-chain"), not at confirmation, so this monitor confidently declared a real stall
# ("không phải do rảnh") on a cluster that was actually completely healthy and idle. Confirmed by
# hand: the exact same probe against the exact same node, using metanode-suite's own
# test-chain/config.json private_keys[0] (a key the CI test suite's own transactions already
# prove is funded and BLS-registered) confirmed in 813ms. So: prefer that known-working key when
# the sibling metanode-suite checkout is present (the common case for anyone running the CI
# tooling this alert is meant to complement) before falling back to the old devnet key, which is
# kept only as a last resort for a bare local_devnet with no metanode-suite checkout at all.
PROBE_TX_KEY="${PROBE_TX_KEY:-}"
if [ -z "$PROBE_TX_KEY" ] && [ -n "$INV_PATH" ]; then
    PROBE_TX_KEY=$(grep -E '^\s*probe_tx_key:' "$INV_PATH" | head -n 1 | awk '{print $2}' | tr -d '"'"'")
fi
PROBE_SUITE_CONFIG="${SCRIPT_DIR}/../../../../metanode-suite/test-simple/test-rpc/test-chain/config.json"
if [ -z "$PROBE_TX_KEY" ] && [ -f "$PROBE_SUITE_CONFIG" ]; then
    PROBE_TX_KEY=$(PROBE_SUITE_CONFIG="$PROBE_SUITE_CONFIG" python3 -c '
import json, os
try:
    c = json.load(open(os.environ.get("PROBE_SUITE_CONFIG", "")))
    print(c.get("private_key", ""))
except Exception:
    print("")
' 2>/dev/null)
fi
if [ -z "$PROBE_TX_KEY" ]; then
    PROBE_TX_KEY="0x9f61a687fbeac9e11d5cfce0fe2dcec035cb2b21eb9c584d8cf90696ce2fc370"
fi
export PROBE_TX_KEY
PROBE_TOOL_SRC="${SCRIPT_DIR}/../../../execution/cmd/tool/tps_latency_probe"
PROBE_TOOL_BIN="${SCRIPT_DIR}/stall_probe_tool"

# Code version this monitor script (and, by extension, whatever's currently deployed alongside
# it) is running from -- 2026-09-09, requested explicitly after a night of alerts where it was
# hard to tell from Telegram alone whether an alert was about the code fix already in place or
# an older deploy still running it. Computed once, included in every alert below. Short hash +
# "-dirty" suffix if this checkout has uncommitted changes (matches `git describe`-style
# convention already used by ansible_deploy.sh's own "Commit: <hash>" banner).
CODE_VERSION="N/A"
if command -v git >/dev/null 2>&1 && git -C "$SCRIPT_DIR" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    CODE_VERSION=$(git -C "$SCRIPT_DIR" rev-parse --short HEAD 2>/dev/null || echo "N/A")
    if [ "$CODE_VERSION" != "N/A" ] && [ -n "$(git -C "$SCRIPT_DIR" status --porcelain 2>/dev/null)" ]; then
        CODE_VERSION="${CODE_VERSION}-dirty"
    fi
fi

# Detect outward-facing server IP (avoid localhost/127.0.0.1 in telegram alerts)
detect_server_ip() {
    local py_ip
    py_ip=$(python3 -c "
import socket, subprocess
try:
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(0.5)
    s.connect(('8.8.8.8', 80))
    ip = s.getsockname()[0]
    s.close()
    if ip and not ip.startswith('127.') and ip != '0.0.0.0':
        print(ip)
        exit(0)
except Exception:
    pass
try:
    out = subprocess.check_output(['hostname', '-I'], text=True).strip()
    for ip in out.split():
        if ip and not ip.startswith('127.') and ':' not in ip and ip != '0.0.0.0':
            print(ip)
            exit(0)
except Exception:
    pass
" 2>/dev/null || true)
    if [ -n "$py_ip" ]; then
        echo "$py_ip"
        return
    fi

    local host_ips
    host_ips=$(hostname -I 2>/dev/null || true)
    for ip in $host_ips; do
        if [[ -n "$ip" && "$ip" != 127.* && "$ip" != *:* && "$ip" != "0.0.0.0" ]]; then
            echo "$ip"
            return
        fi
    done

    echo "127.0.0.1"
}

send_tele() {
    if [ -f "/tmp/metanode_test_in_progress" ] || [ -f "/tmp/parent_chain_test_mode" ] || [ "${METANODE_TEST_MODE:-}" = "true" ]; then
        return
    fi
    if [ -z "$TELEGRAM_BOT_TOKEN" ]; then
        return
    fi
    curl -s -X POST "https://api.telegram.org/bot${TELEGRAM_BOT_TOKEN}/sendMessage" \
        -d chat_id="${TELEGRAM_CHAT_ID}" \
        -d parse_mode="HTML" \
        --data-urlencode text="$1" >/dev/null 2>&1 || true
}

# Helper: Kiểm tra node có nằm trong danh sách bỏ qua giám sát (do test tắt bật node hoặc bảo trì)
is_node_ignored() {
    local node_key="$1"
    local node_id="$2"
    for ign_file in "/tmp/monitors_ignore_nodes" "/tmp/metanode_ignore_nodes" "${SCRIPT_DIR}/ignore_nodes" "/opt/metanode/monitors/ignore_nodes"; do
        if [ -f "$ign_file" ]; then
            local content
            content=$(cat "$ign_file" 2>/dev/null || echo "")
            if echo "$content" | grep -qwE "(all|${node_id}|${node_key}|m${node_id})"; then
                return 0
            fi
        fi
    done
    return 1
}

# Trước khi báo "chain stall" (mục BƯỚC 3 dưới), thử gửi 1 giao dịch thăm dò (probe tx) tới 1
# node còn sống. Nhiều chain (kể cả chain này) KHÔNG tự tạo block rỗng khi không có giao dịch --
# block đứng yên vì đang RẢNH, không phải vì bị treo thật. 1 tx thăm dò sẽ được đưa vào block
# bình thường nếu consensus vẫn khỏe, và ta tránh được cảnh báo giả (2026-09-08, sau khi gặp
# đúng trường hợp này trên cụm thật: chain rảnh vẫn bị báo NGHIÊM TRỌNG).
#
# Trả mã thoát PHÂN BIỆT rõ 3 tình huống khác hẳn nhau (2026-09-08 follow-up: từng gộp chung
# "gửi thất bại" và "gửi được nhưng không xác nhận" làm một -- khiến 1 lần PROBE_TX_KEY sai/thiếu
# đăng ký BLS bị hiểu nhầm thành "đã thử, không phải do rảnh" dù thực ra tool còn chưa gửi được gì):
#   0 = tx thăm dò được xác nhận vào block -- chain khỏe, chỉ đang rảnh.
#   1 = thiếu công cụ/không dựng được binary/không lấy được chain-id -- KHÔNG kết luận được gì.
#   2 = gửi tx bị RPC từ chối ngay (vd sai khóa, tài khoản chưa đăng ký BLS) -- lỗi cấu hình của
#       chính probe, KHÔNG phải bằng chứng chain bị treo.
#   3 = tx được RPC chấp nhận nhưng hết giờ chờ không thấy receipt -- tín hiệu thật đáng ngờ nhất.
send_stall_probe_tx() {
    local node_url="$1"
    [ -z "$node_url" ] && return 1

    # Build tps_latency_probe đúng 1 lần rồi cache lại binary -- cùng kiểu với cách
    # block_hash_checker được build bên dưới (LOCAL MONITOR INITIALIZATION).
    if [ ! -f "$PROBE_TOOL_BIN" ] || [ "${PROBE_TOOL_SRC}/main.go" -nt "$PROBE_TOOL_BIN" ]; then
        if [ -d "$PROBE_TOOL_SRC" ] && command -v go >/dev/null 2>&1; then
            (cd "$PROBE_TOOL_SRC" && go build -o "$PROBE_TOOL_BIN" .) 2>/dev/null || true
        fi
    fi
    [ -x "$PROBE_TOOL_BIN" ] || return 1

    local chain_id_hex chain_id
    chain_id_hex=$(curl -s -m 5 -X POST "$node_url" -H "Content-Type: application/json" -d '{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":1}' 2>/dev/null | jq -r .result 2>/dev/null || echo "")
    [[ "$chain_id_hex" =~ ^0x[0-9a-fA-F]+$ ]] || return 1
    chain_id=$((16#${chain_id_hex#0x}))

    local out
    out=$("$PROBE_TOOL_BIN" -node "$node_url" -chain-id "$chain_id" -n 1 -key "$PROBE_TX_KEY" -max-wait 15s 2>&1)
    LAST_PROBE_OUTPUT="$out"
    if echo "$out" | grep -q "latency="; then
        return 0
    elif echo "$out" | grep -q "send error:"; then
        return 2
    else
        return 3
    fi
}
# Resolve SSH auth for a node: prefers the SSH key (ansible_ssh_private_key_file, tracked in
# rpc_nodes.json's "ssh" section). Falls back to reading ansible_ssh_pass ON DEMAND straight
# from inventory.yml -- for the still-supported devnet-only plaintext-password inventories
# (see inventory.example.yml "Cách 2") -- for use with sshpass. The password is held only in
# the SSH_PASS shell variable for the immediate ssh_remote/scp_remote call below; it is never
# written into rpc_nodes.json/config-m-nodes.json (that was the actual issue #105 fix: those
# files are copied to every cluster node and world-readable-by-default on shared /tmp).
resolve_ssh_auth() {
    local node_key="$1" node_id="$2" rpc_data="$3"
    SSH_USER=$(echo "$rpc_data" | jq -r ".ssh[\"$node_key\"].user // empty" 2>/dev/null || true)
    SSH_PORT=$(echo "$rpc_data" | jq -r ".ssh[\"$node_key\"].port // empty" 2>/dev/null || true)
    SSH_CONN=$(echo "$rpc_data" | jq -r ".ssh[\"$node_key\"].connection // empty" 2>/dev/null || true)
    local key
    key=$(echo "$rpc_data" | jq -r ".ssh[\"$node_key\"].key // empty" 2>/dev/null || true)
    key="${key/#\~/$HOME}"
    SSH_OPTS="-o StrictHostKeyChecking=no"
    SSH_PASS=""

    if [ -n "$key" ] && [ -f "$key" ]; then
        SSH_OPTS="-i $key $SSH_OPTS"
    elif [ "${SSH_CONN:-}" != "local" ] && [ -n "${INV_PATH:-}" ] && [ -f "$INV_PATH" ]; then
        local inv_auth inv_user inv_port inv_conn inv_key b64_pass
        inv_auth=$(SCRIPT_DIR="$SCRIPT_DIR" INV_PATH="$INV_PATH" TARGET_NODE_KEY="$node_key" TARGET_NODE_ID="$node_id" python3 -c '
import base64, os, sys, yaml

inv_path = os.environ.get("INV_PATH", "")
script_dir = os.environ.get("SCRIPT_DIR", "")
node_key = os.environ.get("TARGET_NODE_KEY", "")
node_id_str = os.environ.get("TARGET_NODE_ID", "")
try:
    node_id = int(node_id_str)
except Exception:
    node_id = None

vault = None
vault_candidates = []
env_vault_file = os.environ.get("ANSIBLE_VAULT_PASSWORD_FILE", "").strip()
if env_vault_file:
    vault_candidates.append(env_vault_file)
vault_candidates.extend([
    os.path.join(os.path.dirname(os.path.abspath(inv_path)), ".vault_pass"),
    os.path.join(script_dir, "..", ".vault_pass"),
    os.path.expanduser("~/.vault_pass"),
])
for vf in vault_candidates:
    if os.path.isfile(vf):
        try:
            with open(vf, "rb") as f:
                vpass = f.read().strip()
            if vpass:
                from ansible.parsing.vault import VaultLib, VaultSecret
                from ansible.constants import DEFAULT_VAULT_ID_MATCH
                vault = VaultLib([(DEFAULT_VAULT_ID_MATCH, VaultSecret(vpass))])
                break
        except Exception:
            pass

def vault_constructor(loader, node):
    val = loader.construct_scalar(node)
    if vault and "$ANSIBLE_VAULT" in val:
        try:
            payload = val[val.find("$ANSIBLE_VAULT"):].strip()
            return vault.decrypt(payload.encode("utf-8")).decode("utf-8").strip()
        except Exception:
            return "[VAULT_ENCRYPTED]"
    return "[VAULT_ENCRYPTED]"

yaml.SafeLoader.add_constructor("!vault", vault_constructor)
try:
    with open(inv_path, "r", encoding="utf-8", errors="replace") as f:
        raw_inv = f.read()
    if raw_inv.lstrip().startswith("$ANSIBLE_VAULT"):
        if not vault:
            sys.exit(0)
        raw_inv = vault.decrypt(raw_inv.strip().encode("utf-8")).decode("utf-8")
    d = yaml.safe_load(raw_inv) or {}
except Exception:
    sys.exit(0)
if not isinstance(d, dict):
    sys.exit(0)

all_blk = d.get("all") or {}
all_vars = all_blk.get("vars") or {}
children = all_blk.get("children") or {}

matched_vars = None
# 1. ansible_clusters schema (exec_clusters + parent_chain_nodes)
exec_grp = children.get("exec_clusters") or {}
exec_vars = {**all_vars, **(exec_grp.get("vars") or {})}
for c_val in (exec_grp.get("children") or {}).values():
    if not isinstance(c_val, dict):
        continue
    c_vars = {**exec_vars, **(c_val.get("vars") or {})}
    hosts = c_val.get("hosts") or {}
    if node_key in hosts and isinstance(hosts[node_key], dict):
        matched_vars = {**c_vars, **hosts[node_key]}
        break
if matched_vars is None and node_key in (exec_grp.get("hosts") or {}):
    matched_vars = {**exec_vars, **(exec_grp["hosts"][node_key] or {})}
if matched_vars is None:
    p_grp = children.get("parent_chain_nodes") or {}
    p_vars = {**all_vars, **(p_grp.get("vars") or {})}
    if node_key in (p_grp.get("hosts") or {}):
        matched_vars = {**p_vars, **(p_grp["hosts"][node_key] or {})}

# 2. Legacy deploy/ansible schema (metanode_cluster / all.hosts by node_ids or host key)
if matched_vars is None:
    mc = children.get("metanode_cluster") or {}
    mc_vars = {**all_vars, **(mc.get("vars") or {})}
    mc_hosts = mc.get("hosts") or all_blk.get("hosts") or {}
    if node_key in mc_hosts and isinstance(mc_hosts[node_key], dict):
        matched_vars = {**mc_vars, **mc_hosts[node_key]}
    elif node_id is not None:
        for h in mc_hosts.values():
            if isinstance(h, dict) and node_id in (h.get("node_ids") or []):
                matched_vars = {**mc_vars, **h}
                break

if not matched_vars:
    sys.exit(0)

u = str(matched_vars.get("ansible_user") or "abc")
port = str(matched_vars.get("ansible_port") or 22)
conn = str(matched_vars.get("ansible_connection") or "").strip().lower()
k = str(matched_vars.get("ansible_ssh_private_key_file") or "").strip()
p = matched_vars.get("ansible_ssh_pass", "")
if "{{" in str(p) or not p:
    p = matched_vars.get("ansible_become_pass", "")
p_str = "" if p is None else str(p)
if not p_str or p_str == "[VAULT_ENCRYPTED]" or "{{" in p_str or "}}" in p_str:
    p_str = ""
b64p = base64.b64encode(p_str.encode("utf-8")).decode("ascii")
print(f"{u}|{port}|{conn}|{k}|{b64p}")
' 2>/dev/null || true)
        if [ -n "$inv_auth" ]; then
            IFS='|' read -r inv_user inv_port inv_conn inv_key b64_pass <<< "$inv_auth"
            [ -n "$SSH_USER" ] || SSH_USER="$inv_user"
            [ -n "$SSH_PORT" ] || SSH_PORT="$inv_port"
            [ -n "$SSH_CONN" ] || SSH_CONN="$inv_conn"
            if [ -n "$inv_key" ]; then
                inv_key="${inv_key/#\~/$HOME}"
                if [ -f "$inv_key" ]; then
                    SSH_OPTS="-i $inv_key $SSH_OPTS"
                    b64_pass=""
                fi
            fi
            if [ -n "$b64_pass" ]; then
                SSH_PASS=$(printf '%s' "$b64_pass" | base64 -d 2>/dev/null || true)
            fi
        fi
    fi

    SSH_USER="${SSH_USER:-abc}"
    if ! [[ "${SSH_PORT:-}" =~ ^[0-9]+$ ]]; then
        SSH_PORT=22
    fi
}

is_target_local() {
    local ip="$1" monitor_ip="$2" ssh_conn="${3:-}"
    [ "$ssh_conn" = "local" ] || [ "$ip" = "$monitor_ip" ] || [ "$ip" = "127.0.0.1" ] || [ "$ip" = "localhost" ]
}

ssh_remote() {
    local port="${SSH_PORT:-22}"
    if [ -n "$SSH_PASS" ]; then
        SSHPASS="$SSH_PASS" sshpass -e ssh $SSH_OPTS -p "$port" "$@"
    else
        ssh $SSH_OPTS -o BatchMode=yes -p "$port" "$@"
    fi
}

scp_remote() {
    local port="${SSH_PORT:-22}"
    if [ -n "$SSH_PASS" ]; then
        SSHPASS="$SSH_PASS" sshpass -e scp $SSH_OPTS -P "$port" "$@"
    else
        scp $SSH_OPTS -o BatchMode=yes -P "$port" "$@"
    fi
}

stop_monitor_instance() {
    local pid_file pid
    for pid_file in "$MONITOR_PID_DIR"/*.pid; do
        [ -f "$pid_file" ] || continue
        pid=$(cat "$pid_file" 2>/dev/null || true)
        if [[ "$pid" =~ ^[0-9]+$ ]] && [ -r "/proc/$pid/cmdline" ]; then
            command_line=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null || true)
            if [[ "$command_line" == *start_monitors.sh* || "$command_line" == *block_hash_checker* || "$command_line" == *vote_monitor* ]]; then
                kill "$pid" 2>/dev/null || true
            fi
        fi
        rm -f "$pid_file"
    done
}


# ─── ACTION: IGNORE / UNIGNORE NODES FROM MONITORING ────────────────────────
if [ "${1:-}" == "ignore" ] || [ "${1:-}" == "--ignore" ]; then
    node_to_ignore="${2:-all}"
    mkdir -p /tmp
    echo "$node_to_ignore" >> /tmp/monitors_ignore_nodes
    echo "✅ Đã thêm '$node_to_ignore' vào danh sách bỏ qua giám sát (/tmp/monitors_ignore_nodes)."
    exit 0
fi

if [ "${1:-}" == "unignore" ] || [ "${1:-}" == "--unignore" ]; then
    node_to_unignore="${2:-}"
    if [ -z "$node_to_unignore" ] || [ "$node_to_unignore" == "all" ]; then
        rm -f /tmp/monitors_ignore_nodes 2>/dev/null || true
        echo "✅ Đã xóa toàn bộ danh sách bỏ qua giám sát."
    else
        sed -i "/\b${node_to_unignore}\b/d" /tmp/monitors_ignore_nodes 2>/dev/null || true
        echo "✅ Đã xóa '$node_to_unignore' khỏi danh sách bỏ qua giám sát."
    fi
    exit 0
fi

# ─── ACTION: CHECK STATUS OF MONITORS ─────────────────────────────────────────
if [ "${1:-}" == "status" ] || [ "${1:-}" == "--status" ]; then
    echo "🔍 Trạng thái các tiến trình Monitor ngầm:"
    found=0
    for d in /tmp/metanode-monitors-*; do
        [ -d "$d" ] || continue
        ns="${d#/tmp/metanode-monitors-}"
        for pid_f in "$d"/*.pid; do
            [ -f "$pid_f" ] || continue
            p_name=$(basename "$pid_f" .pid)
            pid=$(cat "$pid_f" 2>/dev/null || echo "")
            if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
                echo "  • [${ns}] ${p_name}: ▶️ RUNNING (PID ${pid})"
                found=1
            else
                echo "  • [${ns}] ${p_name}: ⏹️ STOPPED (stale PID ${pid})"
            fi
        done
    done
    if [ $found -eq 0 ]; then
        echo "  • Chưa có monitor nào đang chạy."
    fi
    exit 0
fi

# ─── ACTION: STOP LOCAL MONITORS ─────────────────────────────────────────────
if [ "${1:-}" == "stop" ] || [ "${1:-}" == "--stop" ]; then
    echo "🛑 Đang dừng monitor namespace ${MONITOR_NAMESPACE}..."
    stop_monitor_instance
    if [ "$MONITOR_NAMESPACE" = "root" ]; then
        # Clean up monitor processes created before per-chain PID files existed.
        pkill -9 -f "[s]tart_monitors.sh health$" || true
        pkill -9 -f "[s]tart_monitors.sh resources$" || true
        pkill -9 -f "[b]lock_hash_checker.*--config config-m-nodes.json" || true
        pkill -9 -f "[v]ote_monitor --daemon --interval 2s$" || true
        pkill -9 -f "go run [m]ain.go.*--no-stop-flag" || true
    else
        NS_RE=$(printf '%s' "$MONITOR_NAMESPACE" | sed 's/[.[\*^$]/\\&/g')
        pkill -9 -f "[s]tart_monitors\.sh (health|resources) ${NS_RE}( |$)" || true
        pkill -9 -f "[b]lock_hash_checker.*--config [^ ]*rpc_nodes\.${NS_RE}\.json" || true
        pkill -9 -f "[v]ote_monitor.*--config [^ ]*rpc_nodes\.${NS_RE}\.json" || true
    fi
    echo "✅ Đã dừng monitor namespace ${MONITOR_NAMESPACE}."
    exit 0
fi

# ─── ACTION: STOP ALL MONITORS ACROSS CLUSTER ────────────────────────────────
if [ "${1:-}" == "stop-all" ] || [ "${1:-}" == "--stop-all" ]; then
    echo "🛑 Đang dừng các tiến trình monitor trên toàn bộ cụm máy..."
    if [ -n "$INV_PATH" ] && command -v ansible >/dev/null 2>&1; then
        ansible metanode_cluster -i "$INV_PATH" -m shell -a "pkill -9 -f '[s]tart_monitors.sh health$' || true; pkill -9 -f '[s]tart_monitors.sh resources$' || true; pkill -9 -f '[b]lock_hash_checker.*--config config-m-nodes.json' || true; pkill -9 -f '[v]ote_monitor --daemon --interval 2s$' || true; pkill -9 -f 'go run [m]ain.go.*--no-stop-flag' || true" >/dev/null 2>&1 || true
    fi
    stop_monitor_instance
    pkill -9 -f "[s]tart_monitors.sh health$" || true
    pkill -9 -f "[s]tart_monitors.sh resources$" || true
    pkill -9 -f "[b]lock_hash_checker.*--config config-m-nodes.json" || true
    pkill -9 -f "[v]ote_monitor --daemon --interval 2s$" || true
    pkill -9 -f "go run [m]ain.go.*--no-stop-flag" || true
    echo "✅ Đã dừng toàn bộ monitors trên tất cả các node."
    exit 0
fi

# ─── PARSE OPTIONAL FROM BLOCK ARGUMENT ──────────────────────────────────────
FROM_BLOCK="${FROM_BLOCK:-}"
for ((i=1; i<=$#; i++)); do
    arg="${!i}"
    if [[ "$arg" == "--from" ]] || [[ "$arg" == "from" ]]; then
        next_idx=$((i+1))
        FROM_BLOCK="${!next_idx}"
    elif [[ "$arg" =~ ^--from=([0-9]+)$ ]] || [[ "$arg" =~ ^from=([0-9]+)$ ]]; then
        FROM_BLOCK="${BASH_REMATCH[1]}"
    elif [[ "$arg" =~ ^[0-9]+$ ]] && [ -z "$FROM_BLOCK" ]; then
        FROM_BLOCK="$arg"
    fi
done

# ─── ACTION: DISTRIBUTED MULTI-HOST MONITOR LAUNCH ───────────────────────────
if [ "${1:-}" == "--all-hosts" ] || [ "${1:-}" == "--all" ] || [ "${1:-}" == "--multi" ]; then
    echo "🌐 Đang khởi động chế độ Giám Sát Chéo Đa Máy (Mutual Cross-Monitoring)..."
    
    # Priority for --all-hosts: monitors/inventory.yml (${SCRIPT_DIR}/inventory.yml)
    if [ -f "${SCRIPT_DIR}/inventory.yml" ]; then
        INV_PATH="${SCRIPT_DIR}/inventory.yml"
    fi

    if [ -n "$INV_PATH" ]; then
        BOT_TOKEN=$(grep -E '^\s*(telegram_bot_token|bot_token):' "$INV_PATH" 2>/dev/null | head -n 1 | awk '{gsub(/["\047]/, ""); print $2}' || true)
        CHAT_ID=$(grep -E '^\s*(telegram_chat_id|chat_id):' "$INV_PATH" 2>/dev/null | head -n 1 | awk '{gsub(/["\047]/, ""); print $2}' || true)
        if [ -n "$BOT_TOKEN" ]; then export TELEGRAM_BOT_TOKEN="$BOT_TOKEN"; fi
        if [ -n "$CHAT_ID" ]; then export TELEGRAM_CHAT_ID="$CHAT_ID"; fi
    fi
    
    if [ -z "$INV_PATH" ] || ! command -v ansible >/dev/null 2>&1; then
        echo -e "⚠️ Không tìm thấy Ansible hoặc inventory.yml. Chuyển về chế độ giám sát cục bộ."
        exec /bin/bash "${SCRIPT_DIR}/start_monitors.sh"
    fi

    # 1. Compile Block Hash Checker cục bộ nếu cần
    BLOCK_CHECKER_DIR="${SCRIPT_DIR}/block_hash_checker"
    if [ -d "$BLOCK_CHECKER_DIR" ]; then
        echo "🔨 Kiểm tra và biên dịch Block Hash Checker..."
        cd "$BLOCK_CHECKER_DIR"
        if [ ! -f "block_hash_checker" ] || [ "main.go" -nt "block_hash_checker" ]; then
            go build -o block_hash_checker main.go || true
        fi
        if [ -n "$TELEGRAM_BOT_TOKEN" ]; then
            echo "TELEGRAM_BOT_TOKEN=$TELEGRAM_BOT_TOKEN" > .env
            echo "TELEGRAM_CHAT_ID=$TELEGRAM_CHAT_ID" >> .env
        fi
        cd "$SCRIPT_DIR"
    fi

    # 2. Sinh rpc_nodes.json và copy sang block_hash_checker
    if [ -n "$PARSE_PY" ]; then
        if [ "$MONITOR_NAMESPACE" = "root" ] && [ -n "$CUSTOM_RPC_JSON_PATH" ]; then
            (umask 077 && python3 "$PARSE_PY" "$INV_PATH" json > "$RPC_JSON_PATH" 2>/dev/null || true)
        else
            (umask 077 && python3 "$PARSE_PY" "$INV_PATH" export >/dev/null 2>&1 || true)
        fi
        chmod 0600 "$RPC_JSON_PATH" 2>/dev/null || true
        if [ -f "$RPC_JSON_PATH" ] && [ -d "$BLOCK_CHECKER_DIR" ] && [ "$MONITOR_NAMESPACE" = "root" ]; then
            cp "$RPC_JSON_PATH" "$BLOCK_CHECKER_DIR/config-m-nodes.json"
            chmod 0600 "$BLOCK_CHECKER_DIR/config-m-nodes.json" 2>/dev/null || true
        fi
    fi

    # 3. Chuẩn bị file copy sang các node (không ghi đè monitors/inventory.yml nếu đã có sẵn)
    if [ ! -f "${SCRIPT_DIR}/inventory.yml" ] && [ -f "$INV_PATH" ]; then
        cp -f "$INV_PATH" "${SCRIPT_DIR}/inventory.yml"
    fi
    if [ -f "$PARSE_PY" ]; then
        if [ "$(readlink -f "$PARSE_PY" 2>/dev/null)" != "$(readlink -f "${SCRIPT_DIR}/parse_inventory.py" 2>/dev/null)" ]; then
            cp -f "$PARSE_PY" "${SCRIPT_DIR}/parse_inventory.py"
        fi
    fi

    echo "📦 Đồng bộ gói Monitor sang tất cả các máy trong cụm..."
    ansible metanode_cluster -i "$INV_PATH" -b -m file -a "path=/opt/metanode/monitors/block_hash_checker state=directory mode=0777 owner=abc group=abc" >/dev/null 2>&1 || true
    ansible metanode_cluster -i "$INV_PATH" -m copy -a "src=${SCRIPT_DIR}/start_monitors.sh dest=/opt/metanode/monitors/start_monitors.sh mode=0755" >/dev/null 2>&1 || true
    if [ -f "${SCRIPT_DIR}/inventory.yml" ]; then
        ansible metanode_cluster -i "$INV_PATH" -m copy -a "src=${SCRIPT_DIR}/inventory.yml dest=/opt/metanode/monitors/inventory.yml mode=0644" >/dev/null 2>&1 || true
    fi
    if [ -f "${SCRIPT_DIR}/parse_inventory.py" ]; then
        ansible metanode_cluster -i "$INV_PATH" -m copy -a "src=${SCRIPT_DIR}/parse_inventory.py dest=/opt/metanode/monitors/parse_inventory.py mode=0755" >/dev/null 2>&1 || true
    fi
    if [ -f "${SCRIPT_DIR}/.env" ]; then
        ansible metanode_cluster -i "$INV_PATH" -m copy -a "src=${SCRIPT_DIR}/.env dest=/opt/metanode/monitors/.env mode=0600" >/dev/null 2>&1 || true
    fi
    if [ -d "$BLOCK_CHECKER_DIR" ]; then
        ansible metanode_cluster -i "$INV_PATH" -m copy -a "src=${BLOCK_CHECKER_DIR}/ dest=/opt/metanode/monitors/block_hash_checker/ mode=preserve" >/dev/null 2>&1 || true
    fi
    VOTE_MONITOR_DIR="${SCRIPT_DIR}/vote_monitor"
    if [ -d "$VOTE_MONITOR_DIR" ]; then
        ansible metanode_cluster -i "$INV_PATH" -b -m file -a "path=/opt/metanode/monitors/vote_monitor state=directory mode=0777 owner=abc group=abc" >/dev/null 2>&1 || true
        ansible metanode_cluster -i "$INV_PATH" -m copy -a "src=${VOTE_MONITOR_DIR}/ dest=/opt/metanode/monitors/vote_monitor/ mode=preserve" >/dev/null 2>&1 || true
    fi

    echo "🚀 Kích hoạt Monitor trên tất cả các máy trong cụm song song..."
    ansible metanode_cluster -i "$INV_PATH" -m shell -a "nohup /bin/bash /opt/metanode/monitors/start_monitors.sh </dev/null >/dev/null 2>&1 & sleep 1" >/dev/null 2>&1 || true

    echo "🎉 Đã khởi động thành công hệ thống giám sát chéo trên TẤT CẢ các máy!"
    exit 0
fi

# ─── WORKER 1: HEALTH MONITOR (Kiểm tra node sống/chết & Server Health) ──────
if [ "${1:-}" == "health" ]; then
    echo "Starting health monitor loop with Smart Crash/Server-Down Detection..."
    declare -A dead_nodes
    declare -A failure_type
    # Phuong an A (2026-09-10): consensus engine tu dung dispatch (khong tu doan tiep khi
    # khong xac nhan duoc voi da so validator, xem processor.rs +
    # note/consensus_local_dag_trust_gap_design_2026-09.md) thay vi crash hay treo im lang --
    # RPC/service van "song" binh thuong nen dead_nodes[] khong bat duoc tinh huong nay, can
    # theo doi rieng. "1" = da alert va CHUA thay bang chung node duoc restart that su (chi
    # reset khi dead_nodes[] ghi nhan mot lan crash/restart that -- xem 2 diem reset ben duoi)
    # -- co chu y KHONG tu "recover" khi dong log chi don gian troi khoi cua so tail, vi thieu
    # bang chung khong phai la bang chung da het treo.
    declare -A consensus_halt_alerted
    # Same idea, separate marker/flag (2026-09-11): CONFIRMED permanent tx-payload loss
    # (block_delivery.rs) rather than SUSPECTED divergence (processor.rs) -- different
    # cause, different runbook, so tracked and alerted independently. Unlike
    # consensus_halt_alerted, this one CAN self-clear without a crash/restart (the retry
    # loop keeps running and may succeed on its own once a peer regains the payload) --
    # see the CONSENSUS-HALT-TX-PAYLOAD-LOST-RECOVERED check below.
    declare -A tx_payload_lost_alerted

    # Chain Stall Detector tracking
    last_seen_block=0
    last_block_progress_ts=$(date +%s)
    last_stall_alert_ts=0
    is_chain_stalled=false
    # 2026-09-08: was a hardcoded 120s -- raised default and made overridable
    # (CHAIN_STALL_THRESHOLD_SEC in .env or the environment) after a real false alarm on an idle
    # chain (no pending txs -> no new block -> looked identical to a real stall from block height
    # alone). The bigger fix for the false-positive itself is send_stall_probe_tx() above, called
    # right before alerting below; this threshold mainly controls how often that probe fires.
    STALL_THRESHOLD_SEC="${CHAIN_STALL_THRESHOLD_SEC:-300}"

    # Lấy IP của máy monitor hiện tại (ưu tiên IP mạng ngoài thay vì localhost)
    MONITOR_IP=$(detect_server_ip)

    while true; do
        INV_PATH=$(get_inv_path)
        PARSE_PY=$(get_parse_py)

        DEFAULT_RPC_JSON_PATH="/tmp/rpc_nodes.${MONITOR_NAMESPACE}.json"
        if [ "$MONITOR_NAMESPACE" = "root" ]; then
            DEFAULT_RPC_JSON_PATH="/tmp/rpc_nodes.json"
        fi

        if { [ -z "$CUSTOM_RPC_JSON_PATH" ] || [ "$CUSTOM_RPC_JSON_PATH" = "$DEFAULT_RPC_JSON_PATH" ]; } && [ -n "$PARSE_PY" ] && [ -n "$INV_PATH" ]; then
            if [ ! -f "$RPC_JSON_PATH" ] || [ "$INV_PATH" -nt "$RPC_JSON_PATH" ]; then
                (umask 077 && python3 "$PARSE_PY" "$INV_PATH" export >/dev/null 2>&1 || true)
                chmod 0600 "$RPC_JSON_PATH" 2>/dev/null || true
            fi
        fi
        
        if [ -f "$RPC_JSON_PATH" ]; then
            RPC_CONFIG_DATA=$(cat "$RPC_JSON_PATH" 2>/dev/null || echo "{}")
            while read -r node_key node_url; do
                node_id=${node_key#m}
                # Kiểm tra nếu node nằm trong danh sách bỏ qua (do test tắt bật node hoặc bảo trì)
                if is_node_ignored "$node_key" "$node_id"; then
                    continue
                fi

                if ! curl -s -m 10 "$node_url" >/dev/null 2>&1 && { sleep 2; ! curl -s -m 10 "$node_url" >/dev/null 2>&1; }; then
                    if is_node_ignored "$node_key" "$node_id"; then
                        continue
                    fi

                    if [ "${dead_nodes[$node_key]:-0}" == "0" ]; then
                        dead_nodes[$node_key]=1
                        ip=$(echo "$node_url" | awk -F/ '{print $3}' | awk -F: '{print $1}')
                        if [ "$ip" == "127.0.0.1" ] || [ "$ip" == "localhost" ] || [ -z "$ip" ]; then
                            ip="$MONITOR_IP"
                        fi
                        resolve_ssh_auth "$node_key" "$node_id" "$RPC_CONFIG_DATA"
                        ssh_user="$SSH_USER"
                        
                        crash_time=$(date +%Y%m%d_%H%M%S)
                        crash_dir="${SCRIPT_DIR}/logs_crash/node_${node_id}_crash_${crash_time}"
                        
                        # ─── BƯỚC 1: PHÂN BIỆT SERVER DOWN vs REBOOT vs MAINTENANCE vs CRASH ──────────────
                        is_local=false
                        if is_target_local "$ip" "$MONITOR_IP" "${SSH_CONN:-}"; then
                            is_local=true
                        fi

                        server_alive=false
                        server_rebooted=false
                        uptime_secs=999999

                        if [ "$is_local" == "true" ]; then
                            server_alive=true
                            uptime_secs=$(cat /proc/uptime 2>/dev/null | awk '{print int($1)}' || echo "999999")
                            if [ "$uptime_secs" -lt 120 ]; then server_rebooted=true; fi
                        else
                            # Thử SSH nhanh 3s kiểm tra máy chủ còn sống không (qua SSH Key)
                            ssh_uptime=$(ssh_remote -o ConnectTimeout=3 "$ssh_user@$ip" "cat /proc/uptime 2>/dev/null | awk '{print int(\$1)}'" </dev/null 2>/dev/null || echo "FAILED")
                            if [ "$ssh_uptime" != "FAILED" ] && [[ "$ssh_uptime" =~ ^[0-9]+$ ]]; then
                                server_alive=true
                                uptime_secs=$ssh_uptime
                                if [ "$uptime_secs" -lt 120 ]; then server_rebooted=true; fi
                            fi
                        fi

                        # ─── BƯỚC 2: XỬ LÝ THEO TỪNG LOẠI SỰ CỐ ──────────────────────
                        if [ "$server_alive" == "false" ]; then
                            # TRƯỜNG HỢP A: SERVER BỊ TẮT / MẤT NGUỒN / MẤT MẠNG
                            failure_type[$node_key]="SERVER_DOWN"
                            send_tele "🚨 <b>[NGHIÊM TRỌNG: MÁY CHỦ MẤT KẾT NỐI / SẬP NGUỒN]</b> 🚨
────────────────────────
🎯 <b>MÁY CHỦ BỊ SẬP (Target Server):</b>
   • <b>IP:</b> <code>${ip}</code>
   • <b>Node bị ảnh hưởng:</b> <code>${node_key}</code> (${node_url})
   • <b>Tình trạng:</b> Mất kết nối SSH/Ping hoàn toàn

📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
   • <b>Mức độ:</b> Thảm họa (Disaster)
────────────────────────
⚠️ Máy chủ vật lý <code>${ip}</code> đang tắt nguồn, đứt mạng hoặc treo cứng OS.
────────────────────────
👉 <b>HƯỚNG DẪN XỬ LÝ CHO DEV:</b>
1. Kiểm tra nguồn điện & kết nối mạng của máy chủ <code>${ip}</code>.
2. Sau khi máy chủ online trở lại, bật lại riêng node <code>${node_key}</code> (giữ nguyên Data):
<code>./ansible_deploy.sh --start --only-node ${node_id}</code>"

                        elif [ "$server_rebooted" == "true" ]; then
                            # TRƯỜNG HỢP B: SERVER VỪA BỊ KHỞI ĐỘNG LẠI (REBOOT) — TEST BỊ DỪNG HẾT
                            failure_type[$node_key]="SERVER_REBOOT"
                            reboot_dir="${SCRIPT_DIR}/logs_crash/server_${ip}_reboot_${crash_time}"
                            mkdir -p "$reboot_dir"

                            # Tự động lưu log lần boot trước để phục vụ debug
                            if [ "$is_local" == "true" ]; then
                                journalctl -b -1 -e -n 100 --no-pager > "$reboot_dir/journal_previous_boot.log" 2>/dev/null || true
                                dmesg -T 2>/dev/null | grep -iE 'oom|panic|killed|segfault|error' | tail -n 50 > "$reboot_dir/dmesg_errors.log" 2>/dev/null || true
                            else
                                ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "journalctl -b -1 -e -n 100 --no-pager" </dev/null > "$reboot_dir/journal_previous_boot.log" 2>/dev/null || true
                                ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "dmesg -T | grep -iE 'oom|panic|killed|segfault|error' | tail -n 50" </dev/null > "$reboot_dir/dmesg_errors.log" 2>/dev/null || true
                            fi

                            # Xóa bớt backup cũ
                            ls -dt "${SCRIPT_DIR}/logs_crash"/* 2>/dev/null | tail -n +6 | xargs rm -rf 2>/dev/null || true

                            send_tele "🚨 <b>[NGHIÊM TRỌNG: MÁY CHỦ VỪA REBOOT — TEST BỊ DỪNG!]</b> 🚨
────────────────────────
🎯 <b>MÁY CHỦ BỊ REBOOT (Target Server):</b>
   • <b>IP:</b> <code>${ip}</code>
   • <b>Node bị ảnh hưởng:</b> <code>${node_key}</code>
   • <b>Khởi động lại:</b> <code>${uptime_secs}s trước</code>

📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
   • <b>Mức độ:</b> Khẩn cấp (Critical)
────────────────────────
⛔ <b>TOÀN BỘ TIẾN TRÌNH TEST / BENCHMARK ĐÃ BỊ DỪNG!</b>
Máy chủ <code>${ip}</code> bị khởi động lại (khả năng do: Kernel Panic, OOM Killer cạn RAM, Quá tải CPU hoặc Sập nguồn).

👉 <b>HƯỚNG DẪN XỬ LÝ CHO DEV:</b>
Khởi động lại riêng node <code>${node_key}</code> (giữ nguyên Data):
<code>./ansible_deploy.sh --start --only-node ${node_id}</code>

🛠 <b>Lệnh kiểm tra nguyên nhân Reboot trực tiếp trên máy ${ip}:</b>
• Xem log lần boot trước:
<code>ssh $ssh_user@$ip \"journalctl -b -1 -e -n 100\"</code>
• Xem log lỗi Kernel / OOM Killer:
<code>ssh $ssh_user@$ip \"dmesg -T | grep -iE 'oom|panic|killed' | tail -n 30\"</code>
• Xem lịch sử reboot:
<code>ssh $ssh_user@$ip \"last reboot | head -n 5\"</code>"

                        else
                            # Kiểm tra xem service có bị dừng chủ động (inactive/deactivating do test hoặc bảo trì) không
                            exec_status="unknown"
                            cons_status="unknown"
                            svc_unit=$(echo "$RPC_CONFIG_DATA" | jq -r ".services[\"$node_key\"] // empty" 2>/dev/null || true)

                            if [ -n "$svc_unit" ]; then
                                if [ "$is_local" == "true" ]; then
                                    exec_status=$(systemctl is-active "$svc_unit" 2>/dev/null || true)
                                else
                                    exec_status=$(ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "systemctl is-active '$svc_unit' 2>/dev/null || true" </dev/null)
                                fi
                                exec_status="${exec_status:-unknown}"
                                cons_status="N/A (single unit)"
                            elif [ "$is_local" == "true" ]; then
                                exec_status=$(systemctl is-active "metanode-execution-$node_id" 2>/dev/null || true)
                                cons_status=$(systemctl is-active "metanode-consensus-$node_id" 2>/dev/null || true)
                                exec_status="${exec_status:-unknown}"
                                cons_status="${cons_status:-unknown}"
                            else
                                exec_status=$(ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "systemctl is-active metanode-execution-$node_id 2>/dev/null || true" </dev/null)
                                cons_status=$(ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "systemctl is-active metanode-consensus-$node_id 2>/dev/null || true" </dev/null)
                                exec_status="${exec_status:-unknown}"
                                cons_status="${cons_status:-unknown}"
                            fi

                            if [ "$exec_status" == "inactive" ] || [ "$exec_status" == "deactivating" ]; then
                                failure_type[$node_key]="MAINTENANCE"
                                dead_nodes[$node_key]=2 # 2 = dừng chủ động (không coi là crash và không alert recovery khi bật lại)
                                echo "ℹ️ Node $node_key ($ip) đang ở trạng thái dừng chủ động ($exec_status). Bỏ qua cảnh báo crash."
                                continue
                            fi

                            # TRƯỜNG HỢP C: NODE CRASH (Server vẫn sống nhưng Service Node bị lỗi/sập)
                            failure_type[$node_key]="NODE_CRASH"
                            mkdir -p "$crash_dir"

                            if [ "$is_local" == "true" ]; then
                                # Kéo nhật ký journalctl mới nhất
                                if [ -n "$svc_unit" ]; then
                                    journalctl -u "$svc_unit" -n 500 --no-pager > "$crash_dir/journal_execution.log" 2>/dev/null || true
                                else
                                    journalctl -u "metanode-execution-$node_id" -n 500 --no-pager > "$crash_dir/journal_execution.log" 2>/dev/null || true
                                    journalctl -u "metanode-consensus-$node_id" -n 500 --no-pager > "$crash_dir/journal_consensus.log" 2>/dev/null || true
                                fi
                                
                                # Kéo panic dump nếu có
                                cp /opt/metanode/node-$node_id/logs/execution/panic.log "$crash_dir/" 2>/dev/null || true
                                
                                # Kéo thư mục log execution ngày mới nhất (chứa execution.log, App.log, IntermediateRoot.log...)
                                mkdir -p "$crash_dir/execution"
                                latest_exec_date_dir=$(ls -dt /opt/metanode/node-$node_id/logs/execution/20* 2>/dev/null | head -n 1 || true)
                                if [ -n "$latest_exec_date_dir" ]; then
                                    cp -r "$latest_exec_date_dir" "$crash_dir/execution/" 2>/dev/null || true
                                fi
                                cp /opt/metanode/node-$node_id/logs/execution/*.log "$crash_dir/execution/" 2>/dev/null || true
                                
                                # Kéo thư mục log consensus ngày mới nhất
                                mkdir -p "$crash_dir/consensus"
                                latest_cons_date_dir=$(ls -dt /opt/metanode/node-$node_id/logs/consensus/20* 2>/dev/null | head -n 1 || true)
                                if [ -n "$latest_cons_date_dir" ]; then
                                    cp -r "$latest_cons_date_dir" "$crash_dir/consensus/" 2>/dev/null || true
                                fi
                                cp /opt/metanode/node-$node_id/logs/consensus/*.log "$crash_dir/consensus/" 2>/dev/null || true
                            else
                                # Kéo nhật ký journalctl mới nhất
                                if [ -n "$svc_unit" ]; then
                                    ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "journalctl -u '$svc_unit' -n 500 --no-pager" </dev/null > "$crash_dir/journal_execution.log" 2>/dev/null || true
                                else
                                    ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "journalctl -u metanode-execution-$node_id -n 500 --no-pager" </dev/null > "$crash_dir/journal_execution.log" 2>/dev/null || true
                                    ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "journalctl -u metanode-consensus-$node_id -n 500 --no-pager" </dev/null > "$crash_dir/journal_consensus.log" 2>/dev/null || true
                                fi
                                
                                # Kéo panic dump nếu có
                                scp_remote -o ConnectTimeout=5 "$ssh_user@$ip:/opt/metanode/node-$node_id/logs/execution/panic.log" "$crash_dir/" </dev/null 2>/dev/null || true
                                
                                # Kéo thư mục log execution ngày mới nhất
                                mkdir -p "$crash_dir/execution"
                                latest_exec_date_dir=$(ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "ls -dt /opt/metanode/node-$node_id/logs/execution/20* 2>/dev/null | head -n 1" </dev/null 2>/dev/null || true)
                                if [ -n "$latest_exec_date_dir" ]; then
                                    scp_remote -r -o ConnectTimeout=5 "$ssh_user@$ip:$latest_exec_date_dir" "$crash_dir/execution/" </dev/null 2>/dev/null || true
                                fi
                                scp_remote -o ConnectTimeout=5 "$ssh_user@$ip:/opt/metanode/node-$node_id/logs/execution/*.log" "$crash_dir/execution/" </dev/null 2>/dev/null || true
                                
                                # Kéo thư mục log consensus ngày mới nhất
                                mkdir -p "$crash_dir/consensus"
                                latest_cons_date_dir=$(ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "ls -dt /opt/metanode/node-$node_id/logs/consensus/20* 2>/dev/null | head -n 1" </dev/null 2>/dev/null || true)
                                if [ -n "$latest_cons_date_dir" ]; then
                                    scp_remote -r -o ConnectTimeout=5 "$ssh_user@$ip:$latest_cons_date_dir" "$crash_dir/consensus/" </dev/null 2>/dev/null || true
                                fi
                                scp_remote -o ConnectTimeout=5 "$ssh_user@$ip:/opt/metanode/node-$node_id/logs/consensus/*.log" "$crash_dir/consensus/" </dev/null 2>/dev/null || true
                            fi

                            # Xóa bớt các thư mục backup cũ, chỉ giữ lại 5 bản mới nhất
                            ls -dt "${SCRIPT_DIR}/logs_crash"/* 2>/dev/null | tail -n +6 | xargs rm -rf 2>/dev/null || true

                            send_tele "🚨 <b>[SỰ CỐ: NODE CRASH / SERVICE SẬP]</b> 🚨
────────────────────────
🎯 <b>MÁY CÓ NODE BỊ SẬP (Target Server):</b>
   • <b>IP:</b> <code>${ip}</code>
   • <b>Node bị sập:</b> <code>${node_key}</code>
   • <b>Execution Service:</b> <code>${exec_status}</code>
   • <b>Consensus Service:</b> <code>${cons_status}</code>

📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
   • <b>Mức độ:</b> Khẩn cấp (Critical)
────────────────────────
👉 <b>HƯỚNG DẪN XỬ LÝ (RUNBOOK CHO DEV):</b>
• <b>Bước 1:</b> Khởi động lại riêng node <code>${node_key}</code> (Giữ nguyên Data):
  <code>./ansible_deploy.sh --start --only-node ${node_id}</code>
  <i>(hoặc fast restart: <code>./ansible_deploy.sh --restart --only-node ${node_id}</code>)</i>

• <b>Bước 2:</b> Nếu restart vẫn sập (hỏng DB hoặc tụt quá xa > 5 epoch): Khôi phục từ Snapshot:
  <code>./ansible_deploy.sh --reset-all --only-node ${node_id} --restore-node ${node_id} --snapshot-url <URL_SNAPSHOT></code>
  ⚠️ <i>LƯU Ý: Tuyệt đối KHÔNG bỏ cờ <code>--only-node ${node_id}</code>!</i>

────────────────────────
📦 <b>Đã tự động sao lưu gói Logs mới nhất!</b>
🛠 <b>Lệnh kéo Logs về máy trạm để Debug:</b>
<code>scp -r $ssh_user@$MONITOR_IP:$crash_dir ./node_${node_id}_crash_${crash_time}</code>"
                        fi
                    fi
                else
                    # ─── KIỂM TRA THÊM: CONSENSUS TỰ DỪNG (Phuong an A) dù node vẫn trả lời RPC ──
                    # Khác 3 tình huống ở trên (server down / reboot / node crash): ở đây RPC vẫn
                    # sống, service vẫn "active" -- consensus engine CHỦ ĐỘNG dừng dispatch vì
                    # không xác nhận được với đa số validator khác trong thời gian dài, thay vì tự
                    # đoán tiếp (xem processor.rs, note/consensus_local_dag_trust_gap_design_2026-09.md).
                    # Quét cửa sổ cuối (200KB) của execution.log trong thư mục NGÀY MỚI NHẤT
                    # (Go logger tự rotate theo ngày + kích thước -- xem execution/pkg/logger,
                    # cùng quy ước glob "logs/execution/*/execution.log" mà ansible_deploy.sh và
                    # phần kéo log crash phía trên đã dùng; Rust log [RUST] đi qua cùng logger
                    # này, KHÔNG PHẢI file phẳng logs/execution/execution.log).
                    ip_for_halt_check=$(echo "$node_url" | awk -F/ '{print $3}' | awk -F: '{print $1}')
                    resolve_ssh_auth "$node_key" "$node_id" "$RPC_CONFIG_DATA"
                    is_local_for_halt_check=false
                    if is_target_local "$ip_for_halt_check" "$MONITOR_IP" "${SSH_CONN:-}"; then
                        is_local_for_halt_check=true
                    fi
                    halt_log_line=""
                    if [ "$is_local_for_halt_check" == "true" ]; then
                        latest_exec_date_dir_for_halt=$(ls -dt /opt/metanode/node-${node_id}/logs/execution/20* 2>/dev/null | head -n 1 || true)
                        if [ -n "$latest_exec_date_dir_for_halt" ]; then
                            halt_log_line=$(tail -c 200000 "$latest_exec_date_dir_for_halt/execution.log" 2>/dev/null | grep "CONSENSUS-HALT-SUSPECTED-DIVERGENCE" | tail -n 1 || true)
                        fi
                    else
                        halt_log_line=$(ssh_remote -o ConnectTimeout=5 "$SSH_USER@$ip_for_halt_check" "d=\$(ls -dt /opt/metanode/node-${node_id}/logs/execution/20* 2>/dev/null | head -n 1); [ -n \"\$d\" ] && tail -c 200000 \"\$d/execution.log\" 2>/dev/null | grep 'CONSENSUS-HALT-SUSPECTED-DIVERGENCE' | tail -n 1" </dev/null 2>/dev/null || true)
                    fi
                    if [ -n "$halt_log_line" ] && [ "${consensus_halt_alerted[$node_key]:-0}" == "0" ]; then
                        consensus_halt_alerted[$node_key]=1
                        send_tele "🛑🚨 <b>[NGHIÊM TRỌNG: CONSENSUS TỰ DỪNG — NGHI NGỜ PHÂN NHÁNH (FORK)]</b> 🛑🚨
────────────────────────
🎯 <b>NODE:</b>
   • <b>IP:</b> <code>${ip_for_halt_check}</code>
   • <b>Node:</b> <code>${node_key}</code> (${node_url})
   • <b>RPC:</b> vẫn phản hồi bình thường — <u>ĐÂY KHÔNG PHẢI node crash/down</u>

📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
   • <b>Mức độ:</b> NGHIÊM TRỌNG NHẤT — không tự phục hồi, cần Operator can thiệp
────────────────────────
⚠️ Consensus engine đã <b>CHỦ ĐỘNG DỪNG</b> dispatch commit vì không thể xác nhận với đa số
validator khác trong thời gian dài (xem PERMANENT-GAP-RECOVERY / Phương án A). Đây là hành
vi AN TOÀN CÓ CHỦ ĐÍCH (giống Sui mainnet: dừng lại thay vì tự đoán tiếp khi không chắc chắn)
— KHÔNG PHẢI bug crash, và <u>KHÔNG được tự ý bỏ qua hoặc restart hàng loạt</u> vì có thể che
giấu một phân nhánh (fork) thật đang tồn tại trên đĩa.
────────────────────────
👉 <b>HƯỚNG DẪN XỬ LÝ (RUNBOOK CHO DEV/OPERATOR) — đọc kỹ trước khi làm gì:</b>
1. <b>KHÔNG restart node này ngay.</b> Trước tiên xác minh block hash/state root của node này
   khớp với ít nhất 2 validator khác đang khỏe (block_hash_checker hoặc so sánh
   <code>eth_getBlockByNumber</code> thủ công).
2. Nếu KHỚP với đa số: có thể an toàn restart để node tự đồng bộ lại:
   <code>./ansible_deploy.sh --restart --only-node ${node_id}</code>
3. Nếu LỆCH với đa số (nghi ngờ fork thật): PHẢI khôi phục từ snapshot đã biết tốt, KHÔNG chỉ
   restart suông:
   <code>./ansible_deploy.sh --reset-all --only-node ${node_id} --restore-node ${node_id} --snapshot-url <URL_SNAPSHOT></code>
4. Chi tiết thiết kế & nguyên nhân gốc: <code>note/consensus_local_dag_trust_gap_design_2026-09.md</code>
────────────────────────
📜 <b>Dòng log gốc:</b>
<code>${halt_log_line}</code>"
                    fi

                    # ─── KIỂM TRA THÊM: MẤT VĨNH VIỄN PAYLOAD GIAO DỊCH (2026-09-11) ──
                    # KHÁC với "nghi ngờ phân nhánh" ở trên: đây là một node đã THỬ hỏi các
                    # peer khác để khôi phục payload một giao dịch bị thiếu (TxPayloadCache
                    # chỉ lưu RAM, mất khi restart) và KHÔNG peer nào còn giữ nó -- thường xảy
                    # ra khi CẢ CỤM restart cùng lúc (vd: deploy code mới toàn cụm) đúng lúc có
                    # giao dịch đang "bay" giữa các node. KHÔNG phải nghi ngờ fork (mọi node
                    # đều đồng ý dữ liệu đã mất), nên hướng xử lý khác hẳn -- xem block_delivery.rs.
                    tx_lost_log_line=""
                    tx_lost_recovered_line=""
                    if [ "$is_local_for_halt_check" == "true" ]; then
                        if [ -n "$latest_exec_date_dir_for_halt" ]; then
                            tx_lost_log_line=$(tail -c 200000 "$latest_exec_date_dir_for_halt/execution.log" 2>/dev/null | grep "CONSENSUS-HALT-TX-PAYLOAD-LOST\]" | tail -n 1 || true)
                            tx_lost_recovered_line=$(tail -c 200000 "$latest_exec_date_dir_for_halt/execution.log" 2>/dev/null | grep "CONSENSUS-HALT-TX-PAYLOAD-LOST-RECOVERED" | tail -n 1 || true)
                        fi
                    else
                        tx_lost_log_line=$(ssh_remote -o ConnectTimeout=5 "$SSH_USER@$ip_for_halt_check" "d=\$(ls -dt /opt/metanode/node-${node_id}/logs/execution/20* 2>/dev/null | head -n 1); [ -n \"\$d\" ] && tail -c 200000 \"\$d/execution.log\" 2>/dev/null | grep 'CONSENSUS-HALT-TX-PAYLOAD-LOST\]' | tail -n 1" </dev/null 2>/dev/null || true)
                        tx_lost_recovered_line=$(ssh_remote -o ConnectTimeout=5 "$SSH_USER@$ip_for_halt_check" "d=\$(ls -dt /opt/metanode/node-${node_id}/logs/execution/20* 2>/dev/null | head -n 1); [ -n \"\$d\" ] && tail -c 200000 \"\$d/execution.log\" 2>/dev/null | grep 'CONSENSUS-HALT-TX-PAYLOAD-LOST-RECOVERED' | tail -n 1" </dev/null 2>/dev/null || true)
                    fi
                    if [ -n "$tx_lost_log_line" ] && [ "${tx_payload_lost_alerted[$node_key]:-0}" == "0" ]; then
                        tx_payload_lost_alerted[$node_key]=1
                        # Extract the stuck commit index (e.g. "Failed to deliver commit 3905 (GEI=141)")
                        # so the alert can give the EXACT command to run, not just point at a doc.
                        stuck_commit_idx=$(echo "$tx_lost_log_line" | grep -oP 'deliver commit \K[0-9]+' || true)
                        send_tele "🛑🚨 <b>[NGHIÊM TRỌNG: MẤT VĨNH VIỄN PAYLOAD GIAO DỊCH]</b> 🛑🚨
────────────────────────
🎯 <b>NODE:</b>
   • <b>IP:</b> <code>${ip_for_halt_check}</code>
   • <b>Node:</b> <code>${node_key}</code> (${node_url})
   • <b>RPC:</b> vẫn phản hồi bình thường — <u>ĐÂY KHÔNG PHẢI node crash/down</u>

📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
   • <b>Mức độ:</b> NGHIÊM TRỌNG — không tự phục hồi bằng restart, cần Operator can thiệp
────────────────────────
⚠️ Node này đã thử hỏi các peer khác để khôi phục payload một giao dịch bị thiếu khỏi
TxPayloadCache (cache RAM, mất khi restart) NHƯNG không peer nào còn giữ nó. Node đang
<b>DỪNG DISPATCH</b> ở đúng commit này để tránh fork (không được phép âm thầm bỏ qua giao
dịch), và sẽ tự thử lại mỗi 10s — <b>KHÁC với "nghi ngờ phân nhánh": đây KHÔNG phải nghi
ngờ fork, mọi node đều đồng ý dữ liệu đã mất thật.</b>
────────────────────────
👉 <b>HƯỚNG DẪN XỬ LÝ:</b>
1. <b>Restart đơn lẻ node này KHÔNG giúp ích</b> nếu dữ liệu đã mất trên toàn cụm (nguyên
   nhân thường là deploy code mới cho CẢ cụm cùng lúc, đúng lúc có giao dịch đang xử lý dở).
   Cụm cũng sẽ TỰ ĐỘNG thử Fast Restart mỗi khi phát hiện CHAIN STALL — bình thường vô hại
   nhưng KHÔNG bao giờ tự sửa được đúng nguyên nhân này (dữ liệu mất khỏi RAM thì restart bao
   nhiêu lần cũng vậy) — xem cảnh báo CHAIN STALL riêng nếu nó cứ lặp lại không dứt.
2. Nếu một validator khác KHÔNG bị mất payload này vẫn còn sống (vd. chỉ 1 node restart,
   các node khác vẫn chạy liên tục): node này sẽ TỰ PHỤC HỒI khi peer đó phản hồi lại, không
   cần can thiệp gì thêm — sẽ có thông báo riêng khi phục hồi xong.
3. Nếu KHÔNG node nào còn payload (mọi peer đều báo <code>NO blocks</code>/thiếu digest lặp
   lại nhiều phút): dùng chính công cụ vận hành đã có sẵn cho đúng trường hợp này —
   <b>quorum-certified skip</b> (<code>admin_attestPayloadLossForCommit</code>), gọi TRÊN CẢ
   4 NODE cho commit bị kẹt${stuck_commit_idx:+ (<code>${stuck_commit_idx}</code>)}:
   <code>curl -s -X POST http://&lt;node-ip&gt;:&lt;rpc-port&gt; -H 'Content-Type: application/json' \\
     -d '{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"&lt;securepassword&gt;\",${stuck_commit_idx:-<commit_index>}],\"id\":1}'</code>
   Lặp lại cho commit kế tiếp nếu nó lại kẹt ngay sau đó (bình thường khi nhiều tx bị mất liên
   tiếp) cho tới khi <code>eth_blockNumber</code> tăng đều trở lại. <u>Đây là quyết định
   KHÔNG THỂ HOÀN TÁC</u> (chính thức công nhận giao dịch đã mất vĩnh viễn) — do đó công cụ
   này CỐ TÌNH không được gọi tự động ở đây, luôn cần Operator xác nhận trước khi chạy.
4. Chi tiết: <code>note/consensus_local_dag_trust_gap_design_2026-09.md</code> mục 10, và
   [[project_consensus_halt_not_guess_phuong_an_a]] mục 22 (điểm 5) cho 1 ví dụ live đã dùng
   đúng quy trình này để giải phóng ~95 commit bị kẹt tích lũy sau nhiều lần restart liên tục.
────────────────────────
📜 <b>Dòng log gốc:</b>
<code>${tx_lost_log_line}</code>"
                    elif [ -n "$tx_lost_recovered_line" ] && [ "${tx_payload_lost_alerted[$node_key]:-0}" == "1" ]; then
                        tx_payload_lost_alerted[$node_key]=0
                        send_tele "✅ <b>[ĐÃ PHỤC HỒI: PAYLOAD GIAO DỊCH ĐÃ KHÔI PHỤC ĐƯỢC]</b> ✅
────────────────────────
🎯 <b>NODE:</b> <code>${node_key}</code> (${ip_for_halt_check})
   • <b>Trạng thái:</b> Đã lấy được payload từ peer, dispatch bình thường trở lại.
📜 <b>Dòng log gốc:</b>
<code>${tx_lost_recovered_line}</code>"
                    fi

                    if [ "${dead_nodes[$node_key]:-0}" == "1" ]; then
                        dead_nodes[$node_key]=0
                        # Node vua trai qua mot lan crash/restart that su -- neu truoc do co
                        # alert CONSENSUS-HALT, process cu da bi thay the boi mot lan khoi dong
                        # moi (co le da duoc Operator xu ly theo runbook o tren), nen cho phep
                        # canh bao lai neu tinh trang lap lai o lan chay moi nay.
                        consensus_halt_alerted[$node_key]=0
                        tx_payload_lost_alerted[$node_key]=0
                        prev_type=${failure_type[$node_key]:-"NODE_CRASH"}
                        ip=$(echo "$node_url" | awk -F/ '{print $3}' | awk -F: '{print $1}')
                        
                        send_tele "✅ <b>[ĐÃ PHỤC HỒI: NODE HOẠT ĐỘNG TRỞ LẠI]</b> ✅
────────────────────────
🎯 <b>MÁY ĐÃ PHỤC HỒI (Target Server):</b>
   • <b>IP:</b> <code>${ip}</code>
   • <b>Node:</b> <code>${node_key}</code> (${node_url})
   • <b>Sự cố trước đó:</b> <code>${prev_type}</code>

📡 <b>MÁY GHI NHẬN PHỤC HỒI (Reporter Server):</b>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
   • <b>Trạng thái:</b> Đã phản hồi RPC bình thường
────────────────────────"
                    elif [ "${dead_nodes[$node_key]:-0}" == "2" ]; then
                        # Node tắt chủ động nay bật lại bình thường, reset cờ êm đềm
                        dead_nodes[$node_key]=0
                        consensus_halt_alerted[$node_key]=0
                        tx_payload_lost_alerted[$node_key]=0
                    fi
                fi
            done < <(jq -r '.nodes | to_entries[] | "\(.key) \(.value)"' "$RPC_JSON_PATH" 2>/dev/null || true)

            # ─── BƯỚC 3: PHÁT HIỆN CHUỖI ĐỨNG IM (CHAIN STALL DETECTOR) ───────────────
            curr_max_block=0
            probe_target_url=""
            while read -r chk_key node_url; do
                chk_id=${chk_key#m}
                if is_node_ignored "$chk_key" "$chk_id"; then
                    continue
                fi
                hex_b=$(curl -s -m 3 -X POST "$node_url" -H "Content-Type: application/json" -d '{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}' 2>/dev/null | jq -r .result 2>/dev/null || echo "")
                if [[ "$hex_b" =~ ^0x[0-9a-fA-F]+$ ]]; then
                    dec_b=$((16#${hex_b#0x}))
                    if [ "$dec_b" -gt "$curr_max_block" ]; then curr_max_block=$dec_b; fi
                    # Nhớ lại 1 node còn phản hồi được để dùng làm đích gửi tx thăm dò bên dưới,
                    # nếu cần -- không cần là node cao nhất, chỉ cần còn sống.
                    if [ -z "$probe_target_url" ]; then probe_target_url="$node_url"; fi
                fi
            done < <(jq -r '.nodes | to_entries[] | "\(.key) \(.value)"' "$RPC_JSON_PATH" 2>/dev/null || true)

            now_ts=$(date +%s)
            if [ "$curr_max_block" -gt 0 ]; then
                if [ "$curr_max_block" -gt "$last_seen_block" ]; then
                    if [ "$is_chain_stalled" == "true" ]; then
                        is_chain_stalled=false
                        send_tele "✅ <b>[ĐÃ PHỤC HỒI: MẠNG TIẾP TỤC SINH BLOCK]</b> ✅
────────────────────────
📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>Hostname:</b> <code>$(hostname)</code>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
🎯 <b>Độ cao Block mới nhất:</b> <code>#${curr_max_block}</code>
📡 <b>Trạng thái:</b> Chuỗi đã thoát khỏi tình trạng treo và tiếp tục tạo block bình thường.
────────────────────────"
                    fi
                    last_seen_block=$curr_max_block
                    last_block_progress_ts=$now_ts
                else
                    stall_duration=$((now_ts - last_block_progress_ts))
                    echo "[DEBUG] stall_duration=$stall_duration, STALL_THRESHOLD_SEC=$STALL_THRESHOLD_SEC, now=$now_ts, last=$last_block_progress_ts"
                    # Nếu block không tăng sau STALL_THRESHOLD_SEC, cảnh báo lặp lại mỗi 15 phút
                    if [ "$stall_duration" -ge "$STALL_THRESHOLD_SEC" ]; then
                        if [ $((now_ts - last_stall_alert_ts)) -ge 900 ]; then
                            # Kiểm tra mempool trước khi báo cáo CHAIN STALL
                            pending_tx_count=0
                            if [ -n "$probe_target_url" ]; then
                                pending_hex=$(curl -s -m 3 -X POST "$probe_target_url" -H "Content-Type: application/json" -d '{"jsonrpc":"2.0","method":"eth_pendingTransactions","params":[],"id":1}' 2>/dev/null | jq '.result | length' 2>/dev/null || echo "0")
                                if [[ "$pending_hex" =~ ^[0-9]+$ ]]; then
                                    pending_tx_count=$pending_hex
                                fi
                            fi

                            consensus_ready="true"
                            if [ -n "$probe_target_url" ]; then
                                ready_val=$(curl -s -m 3 -X POST "$probe_target_url" -H "Content-Type: application/json" -d '{"jsonrpc":"2.0","method":"eth_consensusReady","params":[],"id":1}' 2>/dev/null | jq -r '.result.ready' 2>/dev/null)
                                if [ "$ready_val" == "false" ]; then
                                    consensus_ready="false"
                                fi
                            fi

                            if [ "$consensus_ready" == "false" ]; then
                                echo "✅ [STALL CHECK] Node chưa sẵn sàng (đang Startup/CatchingUp/Syncing). Bỏ qua báo động giả CHAIN STALL."
                                last_block_progress_ts=$now_ts
                            else
                                echo "🔎 [STALL PROBE] Gửi thêm 1 tx thăm dò tới ${probe_target_url:-<không có>} để kiểm tra xem có phải idle không..."
                                probe_status_line="Mempool có $pending_tx_count tx."
                                probe_rc=1
                                if [ -n "$probe_target_url" ]; then
                                    LAST_PROBE_OUTPUT=""
                                    send_stall_probe_tx "$probe_target_url"
                                    probe_rc=$?
                                fi
                                
                                if [ "$probe_rc" -eq 0 ]; then
                                    echo "✅ [STALL CHECK] Tx thăm dò xác nhận thành công! Chuỗi đang bình thường. Bỏ qua."
                                    last_block_progress_ts=$now_ts
                                else
                                    if [ "$probe_rc" -eq 2 ]; then
                                        probe_err_snippet=$(echo "$LAST_PROBE_OUTPUT" | grep "send error:" | head -1 | sed 's/^ *//')
                                        probe_status_line="$probe_status_line | Tx thăm dò: Bị từ chối ngay (${probe_err_snippet:-không rõ lỗi})"
                                        if [ "$pending_tx_count" -eq 0 ]; then
                                            echo "✅ [STALL CHECK] Mempool rỗng, probe fail. Coi như idle."
                                            last_block_progress_ts=$now_ts
                                            continue
                                        fi
                                    elif [ "$probe_rc" -eq 3 ]; then
                                        probe_status_line="$probe_status_line | Tx thăm dò: Hết 15s không thấy receipt (STALL THẬT!)"
                                    fi

                                last_stall_alert_ts=$now_ts
                                is_chain_stalled=true

                                # GITHUB ISSUE #105 FOLLOW-UP (mục 22): before blindly firing the
                                # usual auto-restart, check whether BƯỚC 2 above already flagged an
                                # active, unresolved CONSENSUS-HALT-TX-PAYLOAD-LOST on any node this
                                # same cycle. Confirmed live (mục 22 point 5): a payload-loss halt
                                # produces this EXACT stall signature (height frozen, probe tx never
                                # confirms) but a restart -- single-node OR whole-cluster -- can NEVER
                                # fix it (the missing data is gone from every peer's RAM, not from a
                                # wedged process), so looping `--restart` here forever just burns
                                # ~50s+ of downtime per cycle for zero benefit. Skip it in that case
                                # and point back at the payload-loss alert's runbook instead, which
                                # already gives the exact admin_attestPayloadLossForCommit command.
                                payload_loss_active=false
                                for pla_key in "${!tx_payload_lost_alerted[@]}"; do
                                    if [ "${tx_payload_lost_alerted[$pla_key]}" == "1" ]; then
                                        payload_loss_active=true
                                        break
                                    fi
                                done

                                if [ "$payload_loss_active" == "true" ]; then
                                    send_tele "🚨 <b>[CHUỖI ĐỨNG IM — NGUYÊN NHÂN ĐÃ BIẾT: MẤT PAYLOAD]</b> 🚨
────────────────────────
📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>Hostname:</b> <code>$(hostname)</code>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
🎯 <b>Block hiện tại:</b> <code>#${last_seen_block}</code> (đứng im ${stall_duration}s)
────────────────────────
⚠️ Đã có cảnh báo <b>[MẤT VĨNH VIỄN PAYLOAD GIAO DỊCH]</b> riêng cho node liên quan trong cùng
chu kỳ kiểm tra này — đây gần như chắc chắn là NGUYÊN NHÂN của lần đứng im này, không phải một
sự cố mới. <b>Bỏ qua Fast Restart tự động lần này</b> vì restart không bao giờ sửa được lỗi mất
payload (dữ liệu mất khỏi RAM mọi node, không phải do tiến trình bị kẹt) — xem lại cảnh báo
[MẤT VĨNH VIỄN PAYLOAD GIAO DỊCH] gần nhất để lấy lệnh <code>admin_attestPayloadLossForCommit</code>
chính xác cần chạy.
────────────────────────"
                                else
                                    send_tele "🚨 <b>[NGHIÊM TRỌNG: CHUỖI BỊ ĐỨNG IM / CHAIN STALL]</b> 🚨
────────────────────────
📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>Hostname:</b> <code>$(hostname)</code>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
🎯 <b>TÌNH TRẠNG CONSENSUS / EXECUTION BỊ TREO:</b>
   • <b>Node được kiểm tra:</b> <code>${probe_target_url:-không có}</code>
   • <b>Block hiện tại:</b> <code>#${last_seen_block}</code>
   • <b>Thời gian không tăng block:</b> <code>${stall_duration}s</code> (ngưỡng: ${STALL_THRESHOLD_SEC}s)
   • <b>Trạng thái:</b> ${probe_status_line}
   • <b>Nguyên nhân khả dĩ:</b> Mất kết nối P2P quá f node, deadlock consensus, hoặc stall round.
────────────────────────
👉 <b>HƯỚNG DẪN XỬ LÝ (TỰ ĐỘNG PHỤC HỒI):</b>
Hệ thống phát hiện kẹt vòng lặp Consensus. Đang tự động kích hoạt Fast Restart toàn cụm trong nền để khôi phục!
🟢 <i>An toàn: Giữ nguyên 100% dữ liệu, không tốn thời gian build lại.</i>"

                                    # Auto-recover in background, detached from TTY
                                    echo "[$(date -u)] Auto-recovering chain stall..." >> "${SCRIPT_DIR}/monitors/block_hash_checker/chain_anomalies.log"
                                    (
                                        cd "${SCRIPT_DIR}/.."
                                        export ANSIBLE_FORCE_COLOR=True
                                        export PYTHONUNBUFFERED=1
                                        ./ansible_deploy.sh --restart < /dev/null
                                    ) >/dev/null 2>&1 &
                                fi
                                fi
                            fi
                        fi
                    fi
                fi
            fi
        fi
        sleep 10
    done
    exit 0
fi

# ─── WORKER 2: RESOURCE MONITOR (Kiểm tra RAM/Cgroup MemoryMax/CPU/Disk) ──────
if [ "${1:-}" == "resources" ]; then
    echo "Starting resource monitor loop..."
    declare -A alert_history cpu_streak cpu_first_seen cpu_alerted

    RAM_LIMIT="${RAM_LIMIT:-90}"
    CGROUP_RAM_LIMIT="${CGROUP_RAM_LIMIT:-90}"
    CPU_LIMIT="${CPU_LIMIT:-97}"
    # Consecutive samples over CPU_LIMIT needed before alerting (1 = alert on the first one; raise it to ignore spikes).
    CPU_ALERT_CONSECUTIVE="${CPU_ALERT_CONSECUTIVE:-1}"
    # Every sample over CPU_LIMIT, and the recovery after an alert, is written here.
    CPU_DEBUG_LOG="${CPU_DEBUG_LOG:-$MONITOR_PID_DIR/cpu_debug.log}"
    DISK_LIMIT="${DISK_LIMIT:-95}"
    RESOURCE_CHECK_INTERVAL_SEC="${RESOURCE_CHECK_INTERVAL_SEC:-60}"
    RESOURCE_ALERT_COOLDOWN_SEC="${RESOURCE_ALERT_COOLDOWN_SEC:-1800}"

    RESOURCE_PROBE_SCRIPT='
svc_unit="$1"
fallback_limit="$2"
node_key="$3"
node_id="$4"
cpu_limit="${5:-97}"

read -r ram_total_mb ram_used_mb < <(free -m 2>/dev/null | awk '\''NR==2{print $2, $3}'\'')
ram_pct=0
if [[ "${ram_total_mb:-0}" =~ ^[0-9]+$ ]] && [ "${ram_total_mb:-0}" -gt 0 ] && [[ "${ram_used_mb:-0}" =~ ^[0-9]+$ ]]; then
    ram_pct=$(( ram_used_mb * 100 / ram_total_mb ))
else
    ram_total_mb=0
    ram_used_mb=0
fi

# The second iteration of top is a real 3s average; the first one is not. "cpu_line" is: total user system iowait steal.
top_out=$(LC_ALL=C top -b -n2 -d3 -w 160 2>/dev/null)
cpu_line=$(awk '\''/Cpu\(s\)/{sub(/^[^:]*:/,""); n=split($0,f,","); delete v; for(i=1;i<=n;i++){split(f[i],x," "); v[x[2]]=x[1]} r=sprintf("%.0f %.0f %.0f %.0f %.0f",100-v["id"],v["us"]+v["ni"],v["sy"]+v["hi"]+v["si"],v["wa"],v["st"])} END{print r}'\'' <<< "$top_out")
cpu_pct=${cpu_line%% *}
[[ "${cpu_pct:-}" =~ ^[0-9]+$ ]] || cpu_pct=0

disk_pct=$(df -h / 2>/dev/null | awk '\''NR==2 {print $5}'\'' | tr -d '\''%'\'')
[[ "${disk_pct:-}" =~ ^[0-9]+$ ]] || disk_pct=0

if [ -z "$svc_unit" ] && command -v systemctl >/dev/null 2>&1; then
    for cand in "metanode-${node_key}.service" "metanode-execution-${node_id}.service"; do
        st=$(systemctl show "$cand" -p LoadState --value 2>/dev/null || echo "")
        if [ "$st" = "loaded" ]; then
            svc_unit="$cand"
            break
        fi
    done
fi

cg_pct=0
cg_used_mb=0
cg_total_mb=0
cg_max_mb=0
cg_source="none"
mem_real_bytes=0
mem_cur_bytes=0
mem_max_bytes=0

if [ -n "$svc_unit" ] && command -v systemctl >/dev/null 2>&1; then
    mem_cur=""
    mem_max=""
    main_pid=""
    cg_path=""
    while IFS="=" read -r k v; do
        case "$k" in
            MemoryCurrent) mem_cur="$v" ;;
            MemoryMax) mem_max="$v" ;;
            MainPID) main_pid="$v" ;;
            ControlGroup) cg_path="$v" ;;
        esac
    done < <(systemctl show "$svc_unit" -p MemoryCurrent -p MemoryMax -p MainPID -p ControlGroup 2>/dev/null || true)

    if [[ "$mem_cur" =~ ^[0-9]+$ ]] && [ "$mem_cur" != "18446744073709551615" ] && [ "$mem_cur" -gt 0 ]; then
        mem_cur_bytes="$mem_cur"
    fi

    # Real non-reclaimable cgroup RAM: anon + shmem + kernel - slab_reclaimable (kernel already includes slab on cgroup v2 >= 5.18)
    if [ -n "$cg_path" ] && [ -f "/sys/fs/cgroup${cg_path}/memory.stat" ]; then
        stat_real=$(awk '\''
            $1 == "anon" { anon = $2 }
            $1 == "shmem" { shmem = $2 }
            $1 == "kernel" { has_k = 1; kernel = $2 }
            $1 == "kernel_stack" { kstack = $2 }
            $1 == "pagetables" { pt = $2 }
            $1 == "percpu" { percpu = $2 }
            $1 == "sock" { sock = $2 }
            $1 == "slab_reclaimable" { slab_r = $2 }
            $1 == "slab_unreclaimable" { slab_u = $2 }
            END {
                if (has_k) {
                    r = anon + shmem + kernel - slab_r
                } else {
                    r = anon + shmem + kstack + pt + percpu + sock + slab_u
                }
                if (r < 0) r = 0
                printf "%.0f", r
            }
        '\'' "/sys/fs/cgroup${cg_path}/memory.stat" 2>/dev/null || echo "0")
        if [[ "$stat_real" =~ ^[0-9]+$ ]] && [ "$stat_real" -gt 0 ]; then
            mem_real_bytes="$stat_real"
            cg_source="cgroup_real"
        fi
    fi

    if [ "$mem_real_bytes" -eq 0 ] && [[ "$main_pid" =~ ^[0-9]+$ ]] && [ "$main_pid" -gt 0 ]; then
        rss_kb=$(ps -o rss= -p "$main_pid" 2>/dev/null | awk '\''{print $1}'\'')
        if [[ "$rss_kb" =~ ^[0-9]+$ ]] && [ "$rss_kb" -gt 0 ]; then
            mem_real_bytes=$(( rss_kb * 1024 ))
            cg_source="rss"
        fi
    fi

    if [ "$mem_real_bytes" -eq 0 ] && [ "$mem_cur_bytes" -gt 0 ]; then
        mem_real_bytes="$mem_cur_bytes"
        cg_source="cgroup_total"
    fi

    if [[ "$mem_max" =~ ^[0-9]+$ ]] && [ "$mem_max" != "18446744073709551615" ] && [ "$mem_max" -gt 0 ]; then
        mem_max_bytes="$mem_max"
    elif [ -n "$fallback_limit" ]; then
        case "$fallback_limit" in
            *[Gg])
                num=${fallback_limit%[Gg]}
                [[ "$num" =~ ^[0-9]+$ ]] && mem_max_bytes=$(( num * 1024 * 1024 * 1024 ))
                ;;
            *[Mm])
                num=${fallback_limit%[Mm]}
                [[ "$num" =~ ^[0-9]+$ ]] && mem_max_bytes=$(( num * 1024 * 1024 ))
                ;;
            *[Kk])
                num=${fallback_limit%[Kk]}
                [[ "$num" =~ ^[0-9]+$ ]] && mem_max_bytes=$(( num * 1024 ))
                ;;
            *)
                [[ "$fallback_limit" =~ ^[0-9]+$ ]] && mem_max_bytes="$fallback_limit"
                ;;
        esac
    fi

    if [ "$mem_real_bytes" -gt 0 ]; then
        cg_used_mb=$(( (mem_real_bytes + 524288) / 1048576 ))
    fi
    if [ "$mem_cur_bytes" -gt 0 ]; then
        cg_total_mb=$(( (mem_cur_bytes + 524288) / 1048576 ))
    fi
    if [ "$mem_max_bytes" -gt 0 ]; then
        cg_max_mb=$(( (mem_max_bytes + 524288) / 1048576 ))
        if [ "$mem_real_bytes" -gt 0 ]; then
            cg_pct=$(( mem_real_bytes * 100 / mem_max_bytes ))
        fi
    fi
fi

echo "${ram_pct} ${ram_used_mb} ${ram_total_mb} ${cpu_pct} ${disk_pct} ${cg_pct} ${cg_used_mb} ${cg_total_mb} ${cg_max_mb} ${cg_source} ${svc_unit:-none}"

# Extra diagnostic lines, only when CPU is over the limit. Process names only: arguments may contain secrets.
if [ "$cpu_pct" -ge "$cpu_limit" ]; then
    top_rows() { awk -v n="$1" '\''/^ *PID /{h++; c=0; next} h==2 && NF>=12 && c<n {c++; printf "%s%s(%s) %s%%", (c>1?", ":""), $12, $1, $9}'\''; }
    echo "BREAKDOWN ${cpu_line#* } $(nproc 2>/dev/null || echo 0)"
    echo "PROCS $(top_rows 5 <<< "$top_out")"
    if [[ "${main_pid:-}" =~ ^[0-9]+$ ]] && [ "$main_pid" -gt 0 ]; then
        echo "THREADS $(LC_ALL=C top -H -b -n2 -d1 -w 160 -p "$main_pid" 2>/dev/null | top_rows 3)"
    fi
fi
'

    # Describes whether the chain itself is affected: block, block age, eth_chainId latency, goroutines.
    chain_health_line() {
        local url="${1%/}" health rpc_time goroutines
        health=$(curl -s -m 5 "$url/health" 2>/dev/null | jq -r '"block \(.block), block cuối \(.last_block_age_ms)ms trước, status \(.status)"' 2>/dev/null || true)
        rpc_time=$(curl -sf -m 5 -o /dev/null -w '%{time_total}' -H 'content-type: application/json' \
            -d '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}' "$url/" 2>/dev/null) \
            && rpc_time="$(awk -v t="$rpc_time" 'BEGIN{printf "%.0f", t*1000}')ms" || rpc_time="KHÔNG PHẢN HỒI (5s)"
        goroutines=$(curl -s -m 5 "$url/metrics" 2>/dev/null | awk '$1=="go_goroutines"{print $2}' || true)
        echo "${health:-/health KHÔNG PHẢN HỒI}, chainId ${rpc_time}, goroutine ${goroutines:-?}"
    }

    MONITOR_IP=$(detect_server_ip)

    while true; do
        INV_PATH=$(get_inv_path)
        PARSE_PY=$(get_parse_py)

        DEFAULT_RPC_JSON_PATH="/tmp/rpc_nodes.${MONITOR_NAMESPACE}.json"
        if [ "$MONITOR_NAMESPACE" = "root" ]; then
            DEFAULT_RPC_JSON_PATH="/tmp/rpc_nodes.json"
        fi

        if { [ -z "$CUSTOM_RPC_JSON_PATH" ] || [ "$CUSTOM_RPC_JSON_PATH" = "$DEFAULT_RPC_JSON_PATH" ]; } && [ -n "$PARSE_PY" ] && [ -n "$INV_PATH" ]; then
            if [ ! -f "$RPC_JSON_PATH" ] || [ "$INV_PATH" -nt "$RPC_JSON_PATH" ]; then
                (umask 077 && python3 "$PARSE_PY" "$INV_PATH" export >/dev/null 2>&1 || true)
                chmod 0600 "$RPC_JSON_PATH" 2>/dev/null || true
            fi
        fi

        if [ -f "$RPC_JSON_PATH" ]; then
            RPC_CONFIG_DATA=$(cat "$RPC_JSON_PATH" 2>/dev/null || echo "{}")
            while read -r node_key node_url; do
                node_id=${node_key#m}
                if is_node_ignored "$node_key" "$node_id"; then
                    continue
                fi
                ip=$(echo "$node_url" | awk -F/ '{print $3}' | awk -F: '{print $1}')
                if [ "$ip" == "127.0.0.1" ] || [ "$ip" == "localhost" ] || [ -z "$ip" ]; then
                    ip="$MONITOR_IP"
                fi
                resolve_ssh_auth "$node_key" "$node_id" "$RPC_CONFIG_DATA"
                ssh_user="$SSH_USER"
                svc_unit=$(echo "$RPC_CONFIG_DATA" | jq -r ".services[\"$node_key\"] // empty" 2>/dev/null || true)
                fallback_limit=$(echo "$RPC_CONFIG_DATA" | jq -r ".memory_limits[\"$node_key\"] // empty" 2>/dev/null || true)

                if is_target_local "$ip" "$MONITOR_IP" "${SSH_CONN:-}"; then
                    metrics=$(bash -s -- "$svc_unit" "$fallback_limit" "$node_key" "$node_id" "$CPU_LIMIT" <<< "$RESOURCE_PROBE_SCRIPT" 2>/dev/null || true)
                else
                    metrics=$(ssh_remote -o ConnectTimeout=5 "$ssh_user@$ip" "bash -s -- $(printf '%q %q %q %q %q' "$svc_unit" "$fallback_limit" "$node_key" "$node_id" "$CPU_LIMIT")" <<< "$RESOURCE_PROBE_SCRIPT" 2>/dev/null || true)
                fi

                read -r ram_usage ram_used_mb ram_total_mb cpu_usage disk_usage cg_pct cg_used_mb cg_total_mb cg_max_mb cg_source resolved_svc <<< "$metrics"

                if [[ "${ram_usage:-}" =~ ^[0-9]+$ ]] && [[ "${cpu_usage:-}" =~ ^[0-9]+$ ]] && [[ "${disk_usage:-}" =~ ^[0-9]+$ ]]; then
                    cgroup_over=false
                    if [[ "${cg_max_mb:-0}" =~ ^[0-9]+$ ]] && [ "${cg_max_mb:-0}" -gt 0 ] && [ "${cg_pct:-0}" -ge "$CGROUP_RAM_LIMIT" ]; then
                        cgroup_over=true
                    fi

                    cpu_over=false
                    if [ "$cpu_usage" -ge "$CPU_LIMIT" ]; then
                        cpu_streak[$node_key]=$(( ${cpu_streak[$node_key]:-0} + 1 ))
                        [ "${cpu_streak[$node_key]}" -eq 1 ] && cpu_first_seen[$node_key]=$(date +%s)
                        [ "${cpu_streak[$node_key]}" -ge "$CPU_ALERT_CONSECUTIVE" ] && cpu_over=true
                        cpu_chain=$(chain_health_line "$node_url")
                        {
                            echo "[$(date '+%F %T %Z')] ${node_key} (${ip}) CPU ${cpu_usage}% streak=${cpu_streak[$node_key]}"
                            sed -n '2,$s/^/  /p' <<< "$metrics"
                            echo "  CHAIN ${cpu_chain}"
                        } >> "$CPU_DEBUG_LOG"
                        # Keep the file bounded.
                        if [ "$(wc -l < "$CPU_DEBUG_LOG")" -gt 5000 ]; then
                            tail -n 2500 "$CPU_DEBUG_LOG" > "$CPU_DEBUG_LOG.tmp" && mv "$CPU_DEBUG_LOG.tmp" "$CPU_DEBUG_LOG"
                        fi
                    else
                        if [ "${cpu_alerted[$node_key]:-0}" = "1" ]; then
                            echo "[$(date '+%F %T %Z')] ${node_key} (${ip}) RECOVERED CPU ${cpu_usage}%, over ${CPU_LIMIT}% for about $(( $(date +%s) - cpu_first_seen[$node_key] ))s" >> "$CPU_DEBUG_LOG"
                        fi
                        cpu_streak[$node_key]=0
                        cpu_alerted[$node_key]=0
                    fi

                    if [ "$cgroup_over" = "true" ] || [ "$ram_usage" -ge "$RAM_LIMIT" ] || [ "$cpu_over" = "true" ] || [ "$disk_usage" -ge "$DISK_LIMIT" ]; then
                        current_time=$(date +%s)
                        last_alert=${alert_history[$node_key]:-0}
                        time_diff=$((current_time - last_alert))

                        # A new CPU overload is reported even while the cooldown of a RAM/disk alert is running.
                        if [ "$time_diff" -ge "$RESOURCE_ALERT_COOLDOWN_SEC" ] || { [ "$cpu_over" = "true" ] && [ "${cpu_alerted[$node_key]:-0}" != "1" ]; }; then
                            alert_history[$node_key]=$current_time
                            cpu_detail=""
                            if [ "$cpu_over" = "true" ]; then
                                cpu_alerted[$node_key]=1
                                read -r cpu_us cpu_sy cpu_wa cpu_st cpu_cores <<< "$(sed -n 's/^BREAKDOWN //p' <<< "$metrics")"
                                cpu_procs=$(sed -n 's/^PROCS //p' <<< "$metrics" | sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g')
                                cpu_threads=$(sed -n 's/^THREADS //p' <<< "$metrics" | sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g')
                                cpu_detail="
   • <b>Liên tiếp:</b> ${cpu_streak[$node_key]} lần đo
   • <b>Chi tiết CPU:</b> user ${cpu_us:-?}%, system ${cpu_sy:-?}%, iowait ${cpu_wa:-?}%, steal ${cpu_st:-?}% (${cpu_cores:-?} core)
   • <b>Tiến trình (100% = 1 core):</b> ${cpu_procs:-không đọc được}
   • <b>Luồng của node:</b> ${cpu_threads:-không đọc được}
   • <b>Chain:</b> ${cpu_chain}"
                            fi
                            node_ram_line=""
                            cache_note=""
                            if [ "${cg_total_mb:-0}" -gt 0 ]; then
                                cache_note="; tổng cgroup gồm cache: ${cg_total_mb}MB"
                            fi
                            alert_title="🚨 <b>[CẢNH BÁO: TÀI NGUYÊN QUÁ TẢI]</b> 🚨"
                            if [ "${cg_max_mb:-0}" -gt 0 ]; then
                                node_ram_line="
   • <b>RAM thật Node (<code>${resolved_svc}</code>):</b> <b>${cg_pct}%</b> (${cg_used_mb}MB / ${cg_max_mb}MB, ngưỡng: ${CGROUP_RAM_LIMIT}%${cache_note})"
                                if [ "$cgroup_over" = "true" ]; then
                                    alert_title="🚨 <b>[CẢNH BÁO RAM NODE SẮP CHẠM NGƯỠNG OOM]</b> 🚨"
                                fi
                            elif [ "${cg_used_mb:-0}" -gt 0 ]; then
                                node_ram_line="
   • <b>RAM thật Node (<code>${resolved_svc}</code>):</b> ${cg_used_mb}MB (không đặt MemoryMax${cache_note})"
                            fi

                            send_tele "${alert_title}
────────────────────────
🎯 <b>MÁY BỊ QUÁ TẢI (Target Server):</b>
   • <b>IP:</b> <code>${ip}</code> (Node: <code>${node_key}</code>)${node_ram_line}
   • <b>RAM Máy chủ:</b> ${ram_usage}% (${ram_used_mb}MB / ${ram_total_mb}MB, ngưỡng: ${RAM_LIMIT}%)
   • <b>CPU:</b> ${cpu_usage}% (ngưỡng: ${CPU_LIMIT}%)${cpu_detail}
   • <b>Ổ đĩa (Disk):</b> ${disk_usage}% (ngưỡng: ${DISK_LIMIT}%)

📡 <b>MÁY PHÁT HIỆN & BÁO CÁO (Reporter Server):</b>
   • <b>IP:</b> <code>${MONITOR_IP}</code>
   • <b>Code version:</b> <code>${CODE_VERSION}</code>
   • <b>Mức độ:</b> Cảnh báo (Warning)
────────────────────────"
                        fi
                    else
                        alert_history[$node_key]=0
                    fi
                fi
            done < <(jq -r '.nodes | to_entries[] | "\(.key) \(.value)"' "$RPC_JSON_PATH" 2>/dev/null || true)
        fi
        sleep "$RESOURCE_CHECK_INTERVAL_SEC"
    done
    exit 0
fi

# ─── LOCAL MONITOR INITIALIZATION ────────────────────────────────────────────
echo "🔄 Đang khởi động các tiến trình giám sát trên máy này (${MONITOR_IP:-localhost})..."

# 1. Stop only the previous processes for this chain.
stop_monitor_instance
if [ "$MONITOR_NAMESPACE" = "root" ]; then
    # Clean up legacy root processes which predate PID-file ownership.
    pkill -f "go run [m]ain.go.*--no-stop-flag" || true
    pkill -f "[b]lock_hash_checker.*--config config-m-nodes.json.*--daemon" || true
    pkill -f "[v]ote_monitor --daemon --interval 2s$" || true
    pkill -f "[s]tart_monitors.sh health$" || true
    pkill -f "[s]tart_monitors.sh resources$" || true
fi

# 2. Start Health Monitor in background
CHILD_CONFIG_ARG=()
if [ -n "$CUSTOM_RPC_JSON_PATH" ]; then
    CHILD_CONFIG_ARG=(--config "$CUSTOM_RPC_JSON_PATH")
fi

nohup setsid env MONITOR_NAMESPACE="$MONITOR_NAMESPACE" MONITOR_INVENTORY="${INV_PATH:-}" \
    /bin/bash "${SCRIPT_DIR}/start_monitors.sh" health "$MONITOR_NAMESPACE" ${CHILD_CONFIG_ARG[@]+"${CHILD_CONFIG_ARG[@]}"} > /dev/null 2>&1 &
echo $! > "$MONITOR_PID_DIR/health.pid"
echo "✅ Đã bật Health Monitor (kiểm tra node sống/chết)"

# 3. Start Resource Monitor in background
nohup setsid env MONITOR_NAMESPACE="$MONITOR_NAMESPACE" MONITOR_INVENTORY="${INV_PATH:-}" \
    /bin/bash "${SCRIPT_DIR}/start_monitors.sh" resources "$MONITOR_NAMESPACE" ${CHILD_CONFIG_ARG[@]+"${CHILD_CONFIG_ARG[@]}"} > /dev/null 2>&1 &
echo $! > "$MONITOR_PID_DIR/resources.pid"
echo "✅ Đã bật Resource Monitor (kiểm tra RAM/CPU quá tải)"

# 4. Start Block Hash Checker in background
BLOCK_CHECKER_DIR="${SCRIPT_DIR}/block_hash_checker"
if [ -d "$BLOCK_CHECKER_DIR" ]; then
    INV_PATH=$(get_inv_path)
    PARSE_PY=$(get_parse_py)
    if [ -z "$CUSTOM_RPC_JSON_PATH" ] && [ -n "$PARSE_PY" ] && [ -n "$INV_PATH" ]; then
        if [ ! -f "$RPC_JSON_PATH" ] || [ "$INV_PATH" -nt "$RPC_JSON_PATH" ]; then
            python3 "$PARSE_PY" "$INV_PATH" export >/dev/null 2>&1 || true
            chmod 0600 "$RPC_JSON_PATH" 2>/dev/null || true
        fi
    fi

    if [ -s "$RPC_JSON_PATH" ] && [ "$MONITOR_NAMESPACE" = "root" ]; then
        cp -f "$RPC_JSON_PATH" "$BLOCK_CHECKER_DIR/config-m-nodes.json"
        if [ -d "/opt/metanode/monitors/block_hash_checker" ]; then
            cp -f "$RPC_JSON_PATH" "/opt/metanode/monitors/block_hash_checker/config-m-nodes.json" 2>/dev/null || true
        fi
    fi
    cd "$BLOCK_CHECKER_DIR" || exit 1
    
    if { [ ! -f "block_hash_checker" ] || [ "main.go" -nt "block_hash_checker" ]; } && command -v go >/dev/null 2>&1; then
        go build -o block_hash_checker main.go || true
    fi
    
    if [ -f "block_hash_checker" ]; then
        chmod +x "block_hash_checker"
        BLOCK_CHECKER_BIN="$BLOCK_CHECKER_DIR/block_hash_checker"
        if [ "$MONITOR_NAMESPACE" != "root" ]; then
            BLOCK_WORK_DIR="$MONITOR_PID_DIR/block_hash_checker"
            mkdir -p "$BLOCK_WORK_DIR"
            cd "$BLOCK_WORK_DIR" || exit 1
        fi
        EXTRA_FROM=""
        if [ -n "$FROM_BLOCK" ]; then
            EXTRA_FROM="--from $FROM_BLOCK"
            echo "🎯 Cấu hình Block Hash Monitor bắt đầu từ Block #$FROM_BLOCK"
        fi
        BLOCK_CONFIG="$RPC_JSON_PATH"
        BLOCK_LOG="block_checker_daemon.${MONITOR_NAMESPACE}.log"
        : > "$BLOCK_LOG"
        nohup setsid "$BLOCK_CHECKER_BIN" --watch --interval 5s --config "$BLOCK_CONFIG" --daemon $EXTRA_FROM >> "$BLOCK_LOG" 2>&1 &
        PID=$!
        echo "$PID" > "$MONITOR_PID_DIR/block_hash_checker.pid"
        sleep 2
        
        if ! kill -0 $PID 2>/dev/null; then
            echo -e "\033[0;31m❌ [ERROR] Block Hash Monitor khởi động thất bại!\033[0m"
            echo -e "\033[0;33mChi tiết lỗi trong ${BLOCK_LOG}:\033[0m"
            cat "$BLOCK_LOG" 2>/dev/null || true
        else
            echo "✅ Đã bật Block Hash Monitor (kiểm tra lệch hash)"
        fi
    fi
else
    echo "⚠️ Không tìm thấy thư mục block_hash_checker"
fi

# 5. Start Validator Vote Monitor in background
if [ "$NO_VOTE_MONITOR" = "true" ]; then
    echo "ℹ️ Bỏ qua Validator Vote Monitor (Cụm node không chạy BFT Committee / Chạy Raft Consensus)."
else
    VOTE_NODES_COUNT=0
    if [ -f "$RPC_JSON_PATH" ] && [ -s "$RPC_JSON_PATH" ]; then
        VOTE_NODES_COUNT=$(python3 -c "import json; d=json.load(open('$RPC_JSON_PATH')); print(len(d.get('nodes', d.get('rpc_nodes', {}))))" 2>/dev/null || echo "0")
    fi
    if [ "$VOTE_NODES_COUNT" -lt 2 ]; then
        echo "ℹ️ Bỏ qua Validator Vote Monitor (Cụm node không chạy BFT Committee / Chạy Raft Consensus)."
    else
        VOTE_MONITOR_DIR="${SCRIPT_DIR}/vote_monitor"
        if [ -d "$VOTE_MONITOR_DIR" ]; then
            cd "$VOTE_MONITOR_DIR" || exit 1
            if { [ ! -f "vote_monitor" ] || [ "main.go" -nt "vote_monitor" ]; } && command -v go >/dev/null 2>&1; then
                go build -buildvcs=false -o vote_monitor main.go || true
            fi
            if [ -f "vote_monitor" ]; then
                chmod +x "vote_monitor"
                VOTE_MONITOR_BIN="$VOTE_MONITOR_DIR/vote_monitor"
                if [ "$MONITOR_NAMESPACE" != "root" ]; then
                    VOTE_WORK_DIR="$MONITOR_PID_DIR/vote_monitor"
                    mkdir -p "$VOTE_WORK_DIR"
                    cd "$VOTE_WORK_DIR" || exit 1
                fi
                VOTE_LOG="vote_monitor.${MONITOR_NAMESPACE}.log"
                nohup "$VOTE_MONITOR_BIN" --daemon --interval 2s --config "$RPC_JSON_PATH" --log "$VOTE_LOG" > /dev/null 2>&1 &
                VOTE_PID=$!
                echo "$VOTE_PID" > "$MONITOR_PID_DIR/vote_monitor.pid"
                sleep 1
                if ! kill -0 $VOTE_PID 2>/dev/null; then
                    echo -e "\033[0;31m❌ [ERROR] Validator Vote Monitor khởi động thất bại!\033[0m"
                else
                    echo "✅ Đã bật Validator Vote Monitor (giám sát vote block tuần tự & stall 10p)"
                fi
            fi
            cd "$SCRIPT_DIR" || true
        else
            echo "⚠️ Không tìm thấy thư mục vote_monitor"
        fi
    fi
fi

echo "🎉 Hoàn tất khởi động các Monitors ngầm!"

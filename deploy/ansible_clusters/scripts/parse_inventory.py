#!/usr/bin/env python3
import sys
import os
import json
import fcntl
import tempfile

def parse_inventory(file_path):
    try:
        with open(file_path, 'r') as f:
            content = f.read()
    except Exception as e:
        print(f"Error reading inventory {file_path}: {e}", file=sys.stderr)
        sys.exit(1)

    try:
        import yaml
        def vault_constructor(loader, node):
            return loader.construct_scalar(node)
        yaml.SafeLoader.add_constructor('!vault', vault_constructor)
        data = yaml.safe_load(content)
    except Exception as e:
        print(f"Error parsing YAML from {file_path}: {e}", file=sys.stderr)
        sys.exit(1)

    if not isinstance(data, dict):
        print(f"Invalid YAML structure in {file_path}", file=sys.stderr)
        sys.exit(1)

    global_vars = data.get('all', {}).get('vars', {}) or {}
    p_rpc_port = global_vars.get('parent_chain_rpc_port', 8547)
    p_host = global_vars.get('parent_chain_host', '127.0.0.1')

    children = data.get('all', {}).get('children', {})
    p_nodes = (children.get('parent_chain_nodes') or {}).get('hosts') or {}

    # 1. Parent Chain Nodes (supports multi-validator committee)
    parent_nodes_map = {}
    p_primary = {}
    for h_key, h_val in sorted(p_nodes.items()):
        if not isinstance(h_val, dict):
            h_val = {}
        h_ip = h_val.get('ansible_host', p_host)
        h_port = h_val.get('parent_http_port', p_rpc_port)
        h_net_addr = h_val.get('parent_network_address', '')
        net_port = 4000
        if ':' in h_net_addr:
            try:
                net_port = int(h_net_addr.split(':')[-1])
            except Exception:
                pass
        h_p2p = h_val.get('p2p_port', h_val.get('parent_p2p_port', net_port if net_port != 4000 else global_vars.get('parent_chain_p2p_port', 4000)))
        p_node_info = {
            'name': h_key,
            'ip': h_ip,
            'rpc_port': h_port,
            'rpc_url': f"http://{h_ip}:{h_port}",
            'p2p_port': h_p2p,
            'node_id': h_val.get('parent_node_id', 0),
            'validator_address': h_val.get('parent_validator_address', ''),
            'ssh_user': str(h_val.get('ansible_user', global_vars.get('ansible_user', 'abc')) or 'abc'),
            'ssh_port': int(h_val.get('ansible_port', global_vars.get('ansible_port', 22)) or 22),
            'ssh_key': str(h_val.get('ansible_ssh_private_key_file', global_vars.get('ansible_ssh_private_key_file', '')) or '').strip(),
            'ansible_connection': str(h_val.get('ansible_connection', global_vars.get('ansible_connection', '')) or '').strip().lower(),
        }
        parent_nodes_map[h_key] = p_node_info
        if not p_primary:
            p_primary = p_node_info

    p_info = p_primary

    # 2. Exec Clusters
    exec_cluster_group = children.get('exec_clusters', {}) or {}
    exec_children = exec_cluster_group.get('children', {}) or {}
    exec_hosts = exec_cluster_group.get('hosts', {}) or {}

    if exec_hosts and not exec_children:
        grouped = {}
        for h_key, h_val in exec_hosts.items():
            if not isinstance(h_val, dict):
                continue
            cid = h_val.get('cluster_id', 1)
            cname = h_val.get('cluster_name', f"cluster_{cid}")
            cgroup = f"cluster_{cid}"
            if cgroup not in grouped:
                grouped[cgroup] = {
                    'vars': {'cluster_id': cid, 'cluster_name': cname},
                    'hosts': {}
                }
            grouped[cgroup]['hosts'][h_key] = h_val
        exec_clusters = grouped
    else:
        exec_clusters = exec_children
    clusters_data = {}
    all_nodes_rpc = {}
    all_ws_nodes = {}
    all_https_nodes = {}
    all_wss_nodes = {}
    all_tcp_nodes = {}
    all_raft_nodes = {}
    all_fwd_nodes = {}

    for p_name, p_node in parent_nodes_map.items():
        all_nodes_rpc[p_name] = p_node['rpc_url']
        all_tcp_nodes[p_name] = f"{p_node['ip']}:{p_node['p2p_port']}"

    for c_key, c_val in sorted(exec_clusters.items()):
        if not isinstance(c_val, dict):
            continue
        c_vars = {**global_vars, **(exec_cluster_group.get('vars') or {}), **(c_val.get('vars') or {})}
        c_id = c_vars.get('cluster_id', 1)
        c_name = c_vars.get('cluster_name', c_key)
        c_chain_id = c_vars.get('chain_id', global_vars.get('chain_id', 991))
        c_hosts = c_val.get('hosts', {}) or {}

        c_replicas = {}
        lead_rpc = ''
        lead_addr = ''
        lead_bls_pub = ''
        idx = 0
        for r_key, r_val in sorted(c_hosts.items()):
            if not isinstance(r_val, dict):
                r_val = {}
            # Match inventory inheritance: host values override group defaults.
            r_val = {**c_vars, **r_val}
            r_ip = r_val.get('ansible_host', '127.0.0.1')
            r_rpc = r_val.get('rpc_port', 8545)
            r_p2p = r_val.get('p2p_port', 4200)
            r_raft = r_val.get('raft_port', 7110)
            r_fwd = r_val.get('forward_port', 7210)
            r_boot = r_val.get('raft_bootstrap', False)
            r_addr = r_val.get('address', '')
            r_bls_pub = r_val.get('bls_pubkey', '')

            rpc_url = f"http://{r_ip}:{r_rpc}"
            ws_url = f"ws://{r_ip}:{r_rpc}/ws"
            tcp_ep = f"{r_ip}:{r_p2p}"
            raft_ep = f"{r_ip}:{r_raft}"
            fwd_ep = f"{r_ip}:{r_fwd}"

            r_tls_domain = str(r_val.get('tls_domain', '') or '').strip()
            r_tls_port = int(r_val.get('tls_port', 443) or 443)
            port_suffix = f":{r_tls_port}" if r_tls_port != 443 else ""
            default_https = f"https://{r_tls_domain}{port_suffix}/" if r_tls_domain else ""
            https_url = str(r_val.get('https_url', default_https) or '').strip()
            wss_url = str(r_val.get('wss_url', '') or '').strip()
            if not wss_url and https_url:
                wss_base = https_url.rstrip('/')
                wss_url = wss_base.replace('https://', 'wss://').replace('http://', 'ws://') + '/ws'

            if not lead_rpc or r_boot:
                lead_rpc = rpc_url
                lead_addr = r_addr
                lead_bls_pub = r_bls_pub

            all_nodes_rpc[r_key] = rpc_url
            all_ws_nodes[r_key] = ws_url
            if https_url:
                all_https_nodes[r_key] = https_url
            if wss_url:
                all_wss_nodes[r_key] = wss_url
            all_tcp_nodes[r_key] = tcp_ep
            all_raft_nodes[r_key] = raft_ep
            all_fwd_nodes[r_key] = fwd_ep

            c_replicas[r_key] = {
                'index': idx,
                'ip': r_ip,
                'rpc_port': r_rpc,
                'rpc_url': rpc_url,
                'ws_url': ws_url,
                'https_url': https_url,
                'wss_url': wss_url,
                'tls_domain': r_tls_domain,
                'p2p_port': r_p2p,
                'raft_port': r_raft,
                'forward_port': r_fwd,
                'address': r_addr,
                'bls_pubkey': r_bls_pub,
                'is_bootstrap_leader': r_boot,
                'ssh_user': str(r_val.get('ansible_user', 'abc') or 'abc'),
                'ssh_port': int(r_val.get('ansible_port', 22) or 22),
                'ssh_key': str(r_val.get('ansible_ssh_private_key_file', '') or '').strip(),
                'ansible_connection': str(r_val.get('ansible_connection', '') or '').strip().lower(),
                'systemd_memory_max': str(r_val.get('systemd_memory_max', '') or '').strip(),
            }
            idx += 1

        clusters_data[str(c_id)] = {
            'cluster_id': c_id,
            'cluster_name': c_name,
            'chain_id': c_chain_id,
            'primary_rpc': lead_rpc,
            'primary_address': lead_addr,
            'primary_bls_pubkey': lead_bls_pub,
            'replicas': c_replicas
        }

    return {
        'root_anchor': p_info.get('rpc_url', f"http://{p_host}:{p_rpc_port}"),
        'parent': p_info,
        'parent_nodes': parent_nodes_map,
        'nodes': all_nodes_rpc,
        'rpc_nodes': all_nodes_rpc,
        'ws_nodes': all_ws_nodes,
        'https_nodes': all_https_nodes,
        'wss_nodes': all_wss_nodes,
        'tcp_nodes': all_tcp_nodes,
        'raft_nodes': all_raft_nodes,
        'forward_nodes': all_fwd_nodes,
        'clusters': clusters_data
    }

def build_cluster_rpc_config(c_data, active_replicas=None, default_name='exec1'):
    """Build per-cluster monitor/RPC JSON config without writing any SSH secrets."""
    c_replicas = active_replicas if active_replicas is not None else (c_data.get('replicas') or {})
    c_nodes = {r_k: r_v['rpc_url'] for r_k, r_v in c_replicas.items()}
    ssh_meta = {
        r_k: {
            'user': r_v.get('ssh_user', 'abc'),
            'port': int(r_v.get('ssh_port', 22) or 22),
            'key': r_v.get('ssh_key', ''),
            'connection': r_v.get('ansible_connection', ''),
        }
        for r_k, r_v in c_replicas.items()
    }
    services_meta = {r_k: f"metanode-{r_k}.service" for r_k in c_replicas.keys()}
    memory_limits = {
        r_k: r_v.get('systemd_memory_max', '')
        for r_k, r_v in c_replicas.items()
        if r_v.get('systemd_memory_max')
    }
    return {
        'nodes': c_nodes,
        'rpc_nodes': c_nodes,
        'ws_nodes': {r_k: r_v['ws_url'] for r_k, r_v in c_replicas.items()},
        'tcp_nodes': {r_k: f"{r_v['ip']}:{r_v['p2p_port']}" for r_k, r_v in c_replicas.items()},
        'raft_nodes': {r_k: f"{r_v['ip']}:{r_v['raft_port']}" for r_k, r_v in c_replicas.items()},
        'ssh': ssh_meta,
        'services': services_meta,
        'memory_limits': memory_limits,
        'chain_id': c_data.get('chain_id', 991),
        'cluster_name': c_data.get('cluster_name', default_name),
    }


def export_tmp_files(info, rpc_nodes_file=None):
    if not rpc_nodes_file:
        rpc_nodes_file = os.environ.get("RPC_NODES_JSON_PATH", "/tmp/rpc_nodes.json")
    legacy_private_chains_file = "/tmp/private_chains.json"
    p_rpc = info.get('parent', {}).get('rpc_url') or info.get('root_anchor', 'http://127.0.0.1:8547')
    clusters_info = info.get('clusters', {})

    private_chains_map = {}
    for cid, c in clusters_info.items():
        cid_str = str(cid)
        c_name = c.get('cluster_name', f'exec{cid}')
        alias_name = 'chain_a' if cid_str == '1' else ('chain_b' if cid_str == '2' else f'chain_{cid}')

        c_rpc = {}
        c_ws = {}
        c_tcp = {}
        for idx, (r_name, r) in enumerate(c.get('replicas', {}).items()):
            m_key = f"m{idx}"
            c_rpc[m_key] = r['rpc_url']
            c_ws[m_key] = r['ws_url']
            c_tcp[m_key] = f"{r['ip']}:{r['p2p_port']}"

        c_entry = {
            'cluster_id': int(cid),
            'cluster_name': c_name,
            'chain_id': c.get('chain_id', 991),
            'validators': len(c.get('replicas', {})),
            'rpc_url': c.get('primary_rpc', ''),
            'ws_url': f"{c.get('primary_rpc', '').replace('http', 'ws')}/ws",
            'address': c.get('primary_address', ''),
            'bls_pubkey': c.get('primary_bls_pubkey', ''),
            'rpc_nodes': c_rpc,
            'ws_nodes': c_ws,
            'tcp_nodes': c_tcp
        }

        private_chains_map[alias_name] = c_entry

    # 1. Write merged rpc_nodes_file
    try:
        def is_clean_key(k):
            return not k.startswith('parent_node_') and not k.startswith('exec')

        os.makedirs(os.path.dirname(os.path.abspath(rpc_nodes_file)), exist_ok=True)
        lock_file = f"{rpc_nodes_file}.lock"
        with open(lock_file, 'a', encoding='utf-8') as lock:
            fcntl.flock(lock.fileno(), fcntl.LOCK_EX)
            # Re-read only while holding the shared lock so no public-chain
            # exporter can be overwritten with stale data.
            existing = {}
            if os.path.isfile(rpc_nodes_file):
                try:
                    with open(rpc_nodes_file, 'r', encoding='utf-8') as f:
                        content = f.read().strip()
                        if content:
                            existing = json.loads(content)
                except Exception:
                    existing = {}
            out = dict(existing)
            for map_name in ('nodes', 'rpc_nodes', 'ws_nodes', 'https_nodes', 'wss_nodes', 'tcp_nodes', 'raft_nodes', 'forward_nodes'):
                merged = {k: v for k, v in existing.get(map_name, {}).items() if is_clean_key(k)}
                merged.update(info.get(map_name, {}))
                out[map_name] = merged
            out.update({
                'root_anchor': p_rpc,
                'parent': info.get('parent', {}),
                'parent_nodes': info.get('parent_nodes', {}),
                # This is the single shared endpoint/configuration file (mode 0600).
                'private_chains': private_chains_map
            })
            tmp_file = None
            try:
                with tempfile.NamedTemporaryFile(mode='w', encoding='utf-8', dir='/tmp', delete=False) as f:
                    tmp_file = f.name
                    json.dump(out, f, indent=2)
                os.chmod(tmp_file, 0o600)
                os.replace(tmp_file, rpc_nodes_file)
            finally:
                if tmp_file and os.path.exists(tmp_file):
                    os.unlink(tmp_file)
        # The unified file replaces this retired compatibility artifact.
        if os.path.exists(legacy_private_chains_file):
            os.unlink(legacy_private_chains_file)

        # Export namespace-specific files for start_monitors.sh and block_hash_checker
        active_clusters = set()
        for cid, c_data in info.get('clusters', {}).items():
            c_name = c_data.get('cluster_name', f"exec{cid}")
            c_replicas = c_data.get('replicas', {})
            if c_replicas:
                active_clusters.add(c_name)
                c_file = f"/tmp/rpc_nodes.{c_name}.json"
                c_content = build_cluster_rpc_config(c_data, default_name=c_name)
                c_tmp = None
                try:
                    with tempfile.NamedTemporaryFile(mode='w', encoding='utf-8', dir='/tmp', delete=False) as cf:
                        c_tmp = cf.name
                        json.dump(c_content, cf, indent=2)
                    os.chmod(c_tmp, 0o600)
                    os.replace(c_tmp, c_file)
                except Exception:
                    if c_tmp and os.path.exists(c_tmp):
                        os.unlink(c_tmp)

        # Tự động dọn dẹp các file rác exec*.json cũ không có trong inventory hiện tại
        import glob
        for old_cf in glob.glob('/tmp/rpc_nodes.exec*.json'):
            cf_name = os.path.basename(old_cf).replace('rpc_nodes.', '').replace('.json', '')
            if cf_name not in active_clusters:
                try:
                    os.unlink(old_cf)
                except Exception:
                    pass

        if info.get('parent_nodes'):
            p_file = "/tmp/rpc_nodes.parent.json"
            p_nodes = {p_k: p_v['rpc_url'] for p_k, p_v in info['parent_nodes'].items()}
            p_content = {
                'nodes': p_nodes,
                'rpc_nodes': p_nodes,
                'parent_nodes': info['parent_nodes']
            }
            p_tmp = None
            try:
                with tempfile.NamedTemporaryFile(mode='w', encoding='utf-8', dir='/tmp', delete=False) as pf:
                    p_tmp = pf.name
                    json.dump(p_content, pf, indent=2)
                os.chmod(p_tmp, 0o600)
                os.replace(p_tmp, p_file)
            except Exception:
                if p_tmp and os.path.exists(p_tmp):
                    os.unlink(p_tmp)
        else:
            p_file = "/tmp/rpc_nodes.parent.json"
            if os.path.exists(p_file):
                try:
                    os.unlink(p_file)
                except Exception:
                    pass
    except Exception as e:
        raise RuntimeError(f"Could not write {rpc_nodes_file}: {e}") from e

def print_summary(info):
    print("⚙️ RPC Endpoints (IP & Port):")
    for k, v in info['rpc_nodes'].items():
        print(f"  • {k}: {v}")

    if info['ws_nodes']:
        print("\n🔌 WebSocket Endpoints (WS URL):")
        for k, v in info['ws_nodes'].items():
            print(f"  • {k}: {v}")

    if info.get('https_nodes'):
        print("\n🔒 HTTPS RPC Endpoints (Nginx TLS):")
        for k, v in info['https_nodes'].items():
            print(f"  • {k}: {v}")

    if info.get('wss_nodes'):
        print("\n🔐 Secure WebSocket Endpoints (WSS URL):")
        for k, v in info['wss_nodes'].items():
            print(f"  • {k}: {v}")

    print("\n🌐 TCP Endpoints (P2P / Consensus):")
    for k, v in info['tcp_nodes'].items():
        print(f"  • {k}: {v}")

    if info['raft_nodes']:
        print("\n⛵ Raft Consensus & Forwarding Endpoints:")
        for k, v in info['raft_nodes'].items():
            fwd = info['forward_nodes'].get(k, '')
            fwd_str = f" (Forward: {fwd})" if fwd else ""
            print(f"  • {k}: {v}{fwd_str}")

def check_live_status(info):
    import urllib.request
    import subprocess
    from urllib.parse import urlparse
    print("🔍 Live Service Health Status (Live RPC Check):")
    for name, rpc_url in info['rpc_nodes'].items():
        if 'parent' in name:
            try:
                req = urllib.request.Request(f"{rpc_url}/inbound", headers={'User-Agent': 'curl/7.68.0'})
                with urllib.request.urlopen(req, timeout=2) as resp:
                    print(f"  • {name} ({rpc_url}): ✅ ONLINE (HTTP RPC OK)")
            except Exception:
                print(f"  • {name} ({rpc_url}): ❌ OFFLINE (Unreachable)")
        else:
            try:
                data = json.dumps({"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}).encode('utf-8')
                req = urllib.request.Request(rpc_url, data=data, headers={'Content-Type': 'application/json'})
                with urllib.request.urlopen(req, timeout=2) as resp:
                    res = json.loads(resp.read().decode('utf-8'))
                    b_hex = res.get('result', '')
                    if b_hex:
                        b_num = int(b_hex, 16)
                        print(f"  • {name} ({rpc_url}): ✅ ONLINE (Block: {b_num} / {b_hex})")
                    else:
                        print(f"  • {name} ({rpc_url}): ⚠️ WARNING (Invalid payload)")
            except Exception:
                print(f"  • {name} ({rpc_url}): ❌ OFFLINE (Unreachable)")

    if info.get('https_nodes'):
        print("\n🔒 Live HTTPS Health Status (Nginx TLS Reverse Proxy Check):")
        for name, https_url in info['https_nodes'].items():
            payload = '{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}'
            out = ""
            try:
                proc = subprocess.run(
                    ["curl", "-sS", "-m", "3", "-H", "Content-Type: application/json", "-d", payload, https_url],
                    capture_output=True, text=True
                )
                if proc.returncode == 0 and '"result"' in proc.stdout:
                    out = proc.stdout
                else:
                    parsed_u = urlparse(https_url)
                    host = parsed_u.hostname or ""
                    if host:
                        proc_local = subprocess.run(
                            ["curl", "-sS", "-m", "3", "--resolve", f"{host}:443:127.0.0.1", "-H", "Content-Type: application/json", "-d", payload, https_url],
                            capture_output=True, text=True
                        )
                        if proc_local.returncode == 0 and '"result"' in proc_local.stdout:
                            out = proc_local.stdout
                if out:
                    res = json.loads(out)
                    b_hex = res.get('result', '')
                    if b_hex:
                        b_num = int(b_hex, 16)
                        print(f"  • {name} ({https_url}): ✅ ONLINE TLS (Block: {b_num} / {b_hex})")
                    else:
                        print(f"  • {name} ({https_url}): ⚠️ WARNING (Invalid payload)")
                else:
                    print(f"  • {name} ({https_url}): ❌ OFFLINE (Unreachable)")
            except Exception:
                print(f"  • {name} ({https_url}): ❌ OFFLINE (Unreachable)")

def resolve_target(info, target):
    if not target:
        return ""
    target_clean = target.strip()

    # 1. Parent chain aliases (resolve dynamically by parent_node_id or order in inventory)
    parent_alias_idx = {
        'p0': 0, 'parent0': 0, 'parent_0': 0,
        'p1': 1, 'parent1': 1, 'parent_1': 1,
        'p2': 2, 'parent2': 2, 'parent_2': 2,
        'p3': 3, 'parent3': 3, 'parent_3': 3,
    }
    if target_clean in parent_alias_idx:
        idx = parent_alias_idx[target_clean]
        p_nodes = info.get('parent_nodes', {})
        matched_by_id = [p_name for p_name, p_data in p_nodes.items() if p_data.get('node_id') == idx]
        if len(matched_by_id) == 1:
            return matched_by_id[0]
        p_keys = list(p_nodes.keys())
        if idx < len(p_keys):
            return p_keys[idx]
        return f"parent_node_{idx}"

    if target_clean in ['parent', 'parent_chain', 'parents', 'parent_node', 'parent_nodes']:
        all_p = list(info.get('parent_nodes', {}).keys())
        return ','.join(all_p) if all_p else 'parent_chain_nodes'

    # 2. Execution cluster aliases
    exec_map = {
        'r1': 'exec1_replica1', 'exec1_r1': 'exec1_replica1', '1': 'exec1_replica1',
        'r2': 'exec1_replica2', 'exec1_r2': 'exec1_replica2', '2': 'exec1_replica2',
        'r3': 'exec1_replica3', 'exec1_r3': 'exec1_replica3', '3': 'exec1_replica3',
        'r4': 'exec2_replica1', 'exec2_r1': 'exec2_replica1',
        'r5': 'exec2_replica2', 'exec2_r2': 'exec2_replica2',
        'r6': 'exec2_replica3', 'exec2_r3': 'exec2_replica3',
    }
    if target_clean in exec_map:
        return exec_map[target_clean]

    if target_clean in ['exec1', 'cluster1', 'cluster_1']:
        c1 = info.get('clusters', {}).get('1', {}).get('replicas', {})
        if c1:
            return ','.join(c1.keys())
        return 'exec1_replica1,exec1_replica2,exec1_replica3'

    if target_clean in ['exec2', 'cluster2', 'cluster_2']:
        c2 = info.get('clusters', {}).get('2', {}).get('replicas', {})
        if c2:
            return ','.join(c2.keys())
        return 'exec2_replica1,exec2_replica2,exec2_replica3'

    # 3. Check if target matches IP address or hostname
    matched_nodes = []
    for p_name, p_data in info.get('parent_nodes', {}).items():
        if p_data.get('ip') == target_clean:
            matched_nodes.append(p_name)

    for cid, c_data in info.get('clusters', {}).items():
        for r_name, r_data in c_data.get('replicas', {}).items():
            if r_data.get('ip') == target_clean:
                matched_nodes.append(r_name)

    if matched_nodes:
        return ','.join(matched_nodes)

    return target_clean

if __name__ == '__main__':
    inv_file = sys.argv[1] if len(sys.argv) > 1 else 'inventory.yml'
    mode = sys.argv[2] if len(sys.argv) > 2 else 'summary'

    parsed = parse_inventory(inv_file)

    if mode == 'resolve':
        target = sys.argv[3] if len(sys.argv) > 3 else ''
        print(resolve_target(parsed, target))
        sys.exit(0)

    custom_target = None
    if mode in ['export', '--export'] and len(sys.argv) > 3 and not sys.argv[3].startswith('-'):
        custom_target = sys.argv[3]
    if mode not in ['blocks', '--blocks', 'check_blocks', '--check-blocks']:
        export_tmp_files(parsed, rpc_nodes_file=custom_target)

    if mode == 'json':
        ns_filter = sys.argv[3] if len(sys.argv) > 3 and not sys.argv[3].startswith('-') else None
        if ns_filter in ('root', 'all'):  # the root monitor namespace means the whole inventory, as `json` with no argument
            ns_filter = None
        matched_cluster = None
        for cid, c_data in parsed.get('clusters', {}).items():
            if c_data.get('cluster_name', f"exec{cid}") == ns_filter:
                matched_cluster = c_data
                break
        if matched_cluster:
            c_content = build_cluster_rpc_config(matched_cluster, default_name=ns_filter)
            print(json.dumps(c_content, indent=2))
        elif ns_filter in ['parent', 'parent_chain'] and parsed.get('parent_nodes'):
            p_nodes = {p_k: p_v['rpc_url'] for p_k, p_v in parsed['parent_nodes'].items()}
            print(json.dumps({'nodes': p_nodes, 'rpc_nodes': p_nodes, 'parent_nodes': parsed['parent_nodes']}, indent=2))
        elif ns_filter:
            sys.stderr.write(f"Error: cluster or namespace '{ns_filter}' not found in inventory\n")
            sys.exit(1)
        else:
            print(json.dumps(parsed, indent=2))
    elif mode in ['check', '--check', 'status', '--status']:
        print_summary(parsed)
        print("")
        check_live_status(parsed)
    elif mode in ['blocks', '--blocks', 'check_blocks', '--check-blocks']:
        check_live_status(parsed)
    elif mode in ['summary', 'display', '--summary', '-s']:
        print_summary(parsed)
    elif mode in ['export', '--export']:
        pass
    else:
        print_summary(parsed)

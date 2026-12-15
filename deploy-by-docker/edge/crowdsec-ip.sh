#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
用法：crowdsec-ip.sh 命令 [参数]

  ban IP [时长]        加黑，默认 720h。时长示例：30m、24h、7d
  unban IP             移除该 IP 的封禁
  unban --all          清空所有来源的封禁（含网段和中央 API 下发的封禁），保留白名单
  allow IP [名单名]    加白，默认写入 trusted_ips，首次使用时创建名单
  unallow IP [名单名]  从指定白名单移除，默认为 trusted_ips
  blacklist [--all]    查看本机有效封禁，加 --all 包含中央 API 下发的封禁
  whitelist [名单名]   查看所有白名单及其条目，或查看指定名单的明细

IP 支持单个 IPv4 或 IPv6 地址。
EOF
}

usage_error() {
  usage >&2
  exit 2
}

cscli() {
  docker compose exec -T crowdsec cscli "$@"
}

parse_ip() {
  python3 -c '
import ipaddress, sys
value = sys.argv[1]
try:
    if "%" in value:
        raise ValueError
    print(ipaddress.ip_address(value))
except ValueError:
    sys.exit("请输入有效的单个 IPv4 或 IPv6 地址。")
' "$1"
}

cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
command=${1:-help}
if (( $# > 0 )); then shift; fi

case "$command" in
  ban)
    (( $# == 1 || $# == 2 )) || usage_error
    ip=$(parse_ip "$1")
    duration=${2-720h}
    [[ $duration =~ ^[1-9][0-9]*[smhd]$ ]] || usage_error
    cscli decisions add --ip "$ip" --type ban --duration "$duration" --reason "手动封禁"
    ;;
  unban)
    (( $# == 1 )) || usage_error
    if [[ $1 == --all ]]; then
      # cscli 的 --all 会删除所有类型的决策，这里只删除封禁。
      cscli decisions delete --type ban
    else
      ip=$(parse_ip "$1")
      # 只移除单 IP 封禁，保留覆盖该 IP 的网段封禁。
      cscli decisions delete --ip "$ip" --type ban --contained
    fi
    ;;
  allow|unallow)
    (( $# == 1 || $# == 2 )) || usage_error
    ip=$(parse_ip "$1")
    list=${2-trusted_ips}
    [[ -n $list ]] || usage_error
    if [[ $command == unallow ]]; then
      cscli allowlists remove -- "$list" "$ip"
    else
      if ! cscli allowlists inspect -- "$list" >/dev/null 2>&1; then
        # 两个进程可能同时首次使用同一份名单。
        cscli allowlists create -d "手动管理的可信 IP" -- "$list" ||
          cscli allowlists inspect -- "$list" >/dev/null
      fi
      cscli allowlists add -- "$list" "$ip"
    fi
    ;;
  blacklist)
    (( $# == 0 )) || [[ $# == 1 && $1 == --all ]] || usage_error
    cscli decisions list --type ban --no-simu --limit 0 "$@"
    ;;
  whitelist)
    (( $# <= 1 )) || usage_error
    if (( $# == 1 )); then
      [[ -n $1 ]] || usage_error
      cscli allowlists inspect -- "$1"
    else
      cscli allowlists list -o json | python3 -c '
import json, sys
lists = json.load(sys.stdin)
if not lists:
    print("暂无白名单")
for entry in lists:
    print("[{}]".format(entry["name"]))
    if not entry["items"]:
        print("  （空）")
    for item in entry["items"]:
        expires = item.get("expiration") or ""
        suffix = "  到期 " + expires if expires and not expires.startswith("0001-01-01") else ""
        print("  " + item["value"] + suffix)
'
    fi
    ;;
  help|-h|--help)
    usage
    ;;
  *)
    usage_error
    ;;
esac

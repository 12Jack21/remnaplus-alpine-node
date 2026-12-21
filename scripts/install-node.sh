#!/usr/bin/env bash
# RemnaPlus Debian/systemd native installer
set -euo pipefail

VERSION="1.0.17"
RNL_LANG="${RNL_LANG:-zh}"
export RNL_LANG
PREFIX="/usr/local/bin"
ETC_DIR="/etc/remnanode"
DATA_DIR="/var/lib/remnanode"
LOG_DIR="/var/log/remnanode"
UNIT="/etc/systemd/system/remnawave-node.service"
BIN_NAME="remnanode-lite"
NODE_ENV="${ETC_DIR}/node.env"
SECRET_FILE="${ETC_DIR}/secret.key"
REPO="${RNL_REPO:-12Jack21/remnaplus-alpine-node}"  # must match internal/version/version.go releaseRepo
TAG="${RNL_TAG:-v${VERSION}}"
RNL_RELEASE_BASE_URL="${RNL_RELEASE_BASE_URL:-https://github.com/${REPO}/releases/download/${TAG}}"
SCRIPT_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ]; then
  if resolved_script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" 2>/dev/null && pwd)"; then
    SCRIPT_DIR="$resolved_script_dir"
  fi
fi
if ! command -v curl >/dev/null 2>&1; then
  echo "缺少命令：curl" >&2
  exit 1
fi
if [ -z "$SCRIPT_DIR" ] || [ ! -f "${SCRIPT_DIR}/install-env-helpers.sh" ] || \
   [ ! -f "${SCRIPT_DIR}/install-node-alpine.messages.sh" ]; then
  expected="${RNL_INSTALLER_BUNDLE_SHA256:-}"
  if ! [[ "$expected" =~ ^[A-Fa-f0-9]{64}$ ]]; then
    echo "Standalone installation requires the reviewed RNL_INSTALLER_BUNDLE_SHA256." >&2
    exit 1
  fi
  bootstrap_dir="$(mktemp -d)"
  trap 'rm -rf -- "$bootstrap_dir"' EXIT
  bundle="remnanode-native-installer_${TAG}.tar.gz"
  curl -fsSL "${RNL_RELEASE_BASE_URL}/${bundle}" -o "${bootstrap_dir}/${bundle}"
  printf '%s  %s\n' "${expected,,}" "${bootstrap_dir}/${bundle}" | sha256sum -c -
  while IFS= read -r entry; do
    case "$entry" in
      /*|../*|*/../*|*/..) echo "Unsafe installer bundle entry: $entry" >&2; exit 1 ;;
    esac
  done < <(tar -tzf "${bootstrap_dir}/${bundle}")
  tar --no-same-owner --no-same-permissions -xzf "${bootstrap_dir}/${bundle}" -C "$bootstrap_dir"
  bundled="${bootstrap_dir}/remnanode-native-installer/scripts/install-node.sh"
  if [ ! -f "$bundled" ]; then
    echo "Verified installer bundle does not contain scripts/install-node.sh." >&2
    exit 1
  fi
  RNL_BOOTSTRAPPED=1 bash "$bundled" "$@"
  exit $?
fi
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/install-node-alpine.messages.sh"
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/install-env-helpers.sh"
if [ -f "${SCRIPT_DIR}/../release.env" ]; then
  # shellcheck disable=SC1091
  source "${SCRIPT_DIR}/../release.env"
fi
TAG="$(resolve_install_tag "$REPO" "v${VERSION}")"
RNL_RELEASE_BASE_URL="${RNL_RELEASE_BASE_URL:-https://github.com/${REPO}/releases/download/${TAG}}"
INSTALL_XRAY="${RNL_INSTALL_XRAY:-1}"
SKIP_XRAY="${RNL_SKIP_XRAY:-0}"
INSTALL_NEXTTRACE="${RNL_INSTALL_NEXTTRACE:-1}"
SKIP_NEXTTRACE="${RNL_SKIP_NEXTTRACE:-0}"
NEXTTRACE_TINY_VERSION="v1.7.4"
SECRET_FILE_ARG=""
INSTALL_TMP=""
BINARY_BACKUP=""
UNIT_BACKUP=""
BINARY_ACTIVATED=0
UNIT_ACTIVATED=0

YES=0
DRY_RUN=0
LOW_MEMORY=0
PORT_EXPLICIT=0
ACTION=""
UNINSTALL_MODE=""
STAGE="初始化"

usage() {
  cat <<EOF
用法：install-node.sh [选项]

Remnawave Node Lite (Go) ${VERSION} — 安装 / 升级 / 卸载

无参数时在终端显示菜单；非交互请指定动作：
  --install           安装（或覆盖升级二进制，保留 node.env）
  --upgrade           仅升级二进制
  --uninstall         卸载

其它选项：
  --yes, -y           跳过确认
  --dry-run           预览
  --skip-xray         跳过 rw-core
  --skip-nexttrace    跳过 nexttrace-tiny（三网回程检测）
  --low-memory        低内存模式
  --port PORT         监听端口（默认 2222）
  --secret-file PATH  从文件导入 Secret Key
  --help, -h          帮助
  --version           版本

一键入口（推荐）：
  使用 Dashboard 复制的校验安装命令；它会固定发布标签和安装包 SHA-256。
EOF
}

version() {
  echo "remnawave-node-lite install ${VERSION}"
}

while [ $# -gt 0 ]; do
  case "$1" in
    --install) ACTION=install ;;
    --upgrade) ACTION=upgrade ;;
    --uninstall) ACTION=uninstall ;;
    --menu) ACTION=menu ;;
    --yes|-y) YES=1 ;;
    --dry-run) DRY_RUN=1 ;;
    --skip-xray) SKIP_XRAY=1 ;;
    --skip-nexttrace) SKIP_NEXTTRACE=1 ;;
    --low-memory) LOW_MEMORY=1 ;;
    --port)
      NODE_PORT="${2:-}"
      if [ -z "$NODE_PORT" ]; then
        echo "--port 需要端口号" >&2
        exit 1
      fi
      PORT_EXPLICIT=1
      shift 2
      continue
      ;;
    --secret-file)
      SECRET_FILE_ARG="${2:-}"
      if [ -z "$SECRET_FILE_ARG" ]; then
        echo "--secret-file 需要文件路径" >&2
        exit 1
      fi
      shift 2
      continue
      ;;
    --help|-h) usage; exit 0 ;;
    --version) version; exit 0 ;;
    *)
      echo "未知参数：$1" >&2
      usage
      exit 1
      ;;
  esac
  shift
done

on_error() {
  local exit_code=$?
  trap - ERR
  echo "安装失败：${STAGE}" >&2
  echo "失败命令：${BASH_COMMAND}" >&2
  if [ "$BINARY_ACTIVATED" -eq 1 ] || [ "$UNIT_ACTIVATED" -eq 1 ]; then
    rollback_activation || true
  fi
  exit "$exit_code"
}

trap on_error ERR

cleanup_install_tmp() {
  if [ -n "$INSTALL_TMP" ] && [ -d "$INSTALL_TMP" ]; then
    rm -rf -- "$INSTALL_TMP"
  fi
}

trap cleanup_install_tmp EXIT

step() {
  STAGE="$1"
  echo "==> $1"
}

run() {
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] $*"
  else
    "$@"
  fi
}

read_tty() {
  local _var="$1"
  local _prompt="${2:-}"
  local _line=""
  if [ -n "$_prompt" ]; then
    if [ -t 0 ]; then
      read -r -p "$_prompt" _line || _line=""
    elif [ -r /dev/tty ]; then
      read -r -p "$_prompt" _line </dev/tty || _line=""
    else
      return 1
    fi
  else
    if [ -t 0 ]; then
      read -r _line || _line=""
    elif [ -r /dev/tty ]; then
      read -r _line </dev/tty || _line=""
    else
      return 1
    fi
  fi
  printf -v "$_var" '%s' "$_line"
}

script_dir() {
  if [ -n "${BASH_SOURCE[0]:-}" ]; then
    cd "$(dirname "${BASH_SOURCE[0]}")" && pwd
  else
    echo ""
  fi
}

run_sibling_script() {
  local name="$1"
  shift
  local dir
  dir="$(script_dir)"
  if [ -n "$dir" ] && [ -f "${dir}/${name}" ]; then
    bash "${dir}/${name}" "$@"
  else
    echo "Verified installer bundle is missing scripts/${name}." >&2
    exit 1
  fi
}

show_menu() {
  echo
  echo "RemnaPlus Native Node ${VERSION} (contract 2.8.0)"
  echo "  1) 安装"
  echo "  2) 升级"
  echo "  3) 卸载"
  echo "  4) 退出"
  echo
  local choice=""
  read_tty choice "请选择 [1-4]: " || {
    echo "无法读取输入。非交互请用: --install | --upgrade | --uninstall" >&2
    exit 1
  }
  case "$choice" in
    1) ACTION=install ;;
    2) ACTION=upgrade ;;
    3) ACTION=uninstall ;;
    4) exit 0 ;;
    *)
      echo "无效选择：${choice}" >&2
      exit 1
      ;;
  esac
}

show_uninstall_menu() {
  echo
  echo "卸载选项："
  echo "  1) 仅卸服务（保留 node.env / rw-core）"
  echo "  2) 完全卸载（配置+日志+rw-core 全删）"
  echo "  3) 返回"
  local choice=""
  read_tty choice "请选择 [1-3]: " || exit 1
  case "$choice" in
    1) UNINSTALL_MODE=keep ;;
    2) UNINSTALL_MODE=full ;;
    3) exit 0 ;;
    *)
      echo "无效选择" >&2
      exit 1
      ;;
  esac
}

dispatch_action() {
  case "$ACTION" in
    install) do_install ;;
    upgrade) do_upgrade ;;
    uninstall)
      show_uninstall_menu
      do_uninstall
      ;;
    menu) show_menu; dispatch_action ;;
    *)
      echo "未知动作：${ACTION}" >&2
      usage
      exit 1
      ;;
  esac
}

require_root() {
  if [ "$DRY_RUN" -eq 1 ]; then
    return 0
  fi
  if [ "$(id -u)" -ne 0 ]; then
    echo "请使用 root 运行：sudo bash install-node.sh" >&2
    exit 1
  fi
}

redirect_alpine() {
  if [ "$DRY_RUN" -eq 1 ]; then
    return 0
  fi
  if [ -f /etc/alpine-release ]; then
    echo "检测到 Alpine Linux，请使用专用安装脚本："
    echo "请在 Dashboard 选择 Alpine Native 并复制校验安装命令。"
    exit 1
  fi
}

require_debian() {
  local os_release_file="${RNL_OS_RELEASE_FILE:-/etc/os-release}"
  local systemd_runtime_dir="${RNL_SYSTEMD_RUNTIME_DIR:-/run/systemd/system}"
  if [ "$DRY_RUN" -eq 1 ] && [ -z "${RNL_OS_RELEASE_FILE:-}" ]; then
    return 0
  fi
  if [ ! -r "$os_release_file" ]; then
    echo "无法确认操作系统；Debian Native 仅支持 Debian 12 或 13。" >&2
    exit 1
  fi
  # shellcheck disable=SC1091
  source "$os_release_file"
  if [ "${ID:-}" != "debian" ]; then
    echo "不支持的系统：${PRETTY_NAME:-${ID:-unknown}}；Debian Native 仅支持 Debian 12 或 13。" >&2
    exit 1
  fi
  case "${VERSION_ID:-}" in
    12|13) ;;
    *)
      echo "不支持的 Debian 版本：${VERSION_ID:-unknown}；仅支持 Debian 12 或 13。" >&2
      exit 1
      ;;
  esac
  if [ ! -d "$systemd_runtime_dir" ]; then
    echo "Debian Native 需要 systemd。" >&2
    exit 1
  fi
}

install_dependencies() {
  step "安装 Debian 运行依赖"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] apt-get install ca-certificates curl tar gzip unzip iproute2 nftables procps vnstat"
    return 0
  fi
  export DEBIAN_FRONTEND=noninteractive
  apt-get update
  apt-get install -y --no-install-recommends \
    ca-certificates curl tar gzip unzip iproute2 nftables procps vnstat
}

# vnStat drops samples above MaxBandwidth, and virtio NICs report no speed, so it
# falls back to 1000 Mbit and loses multi-Gbit bursts. Keep 0 (no limit) or any
# explicit value of at least 10000. Prints "changed" when the file was rewritten.
ensure_vnstat_max_bandwidth() {
  local conf="${1:-/etc/vnstat.conf}" current tmp
  [ -f "$conf" ] || : > "$conf"
  current="$(awk '$1 == "MaxBandwidth" { value = $2 } END { print value }' "$conf")"
  case "$current" in
    '' | *[!0-9]*) ;;
    *) if [ "$current" -eq 0 ] || [ "$current" -ge 10000 ]; then return 0; fi ;;
  esac
  tmp="$conf.remnaplus.$$"
  awk '/^[[:space:]]*[;#]?[[:space:]]*MaxBandwidth[[:space:]]/ { if (!done) print "MaxBandwidth 10000"; done = 1; next }
    { print }
    END { if (!done) print "MaxBandwidth 10000" }' "$conf" > "$tmp"
  cat "$tmp" > "$conf"
  rm -f "$tmp"
  echo changed
}

setup_vnstat() {
  step "配置主机 vnStat"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] set MaxBandwidth 10000 in /etc/vnstat.conf"
    echo "[dry-run] systemctl enable --now vnstat"
    echo "[dry-run] verify default-route interface is tracked and current"
    return 0
  fi
  local interface
  interface="$(ip -o route show default | awk '{print $5; exit}')"
  if [ -z "$interface" ]; then
    echo "找不到默认路由网卡，无法配置 vnStat。" >&2
    exit 1
  fi
  local bandwidth_result
  bandwidth_result="$(ensure_vnstat_max_bandwidth /etc/vnstat.conf)"
  systemctl enable --now vnstat.service
  if [ "$bandwidth_result" = changed ]; then
    systemctl restart vnstat.service
  fi
  if ! vnstat --iflist 2>/dev/null | tr ' ' '\n' | grep -Fxq "$interface"; then
    vnstat --add -i "$interface"
    systemctl restart vnstat.service
  fi
  if ! vnstat --json -i "$interface" >/dev/null; then
    echo "vnStat 无法读取默认路由网卡 ${interface}。" >&2
    exit 1
  fi
  echo "vnStat 已跟踪默认路由网卡：${interface}"
}

require_command() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "缺少命令：$1" >&2
    exit 1
  fi
}

validate_port() {
  local port="$1"
  if ! [[ "$port" =~ ^[0-9]+$ ]] || [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
    echo "无效端口：${port}（有效范围 1-65535）" >&2
    exit 1
  fi
}

effective_node_port() {
  echo "${NODE_PORT:-2222}"
}

configured_node_port() {
  if [ -f "$NODE_ENV" ] && grep -q '^NODE_PORT=' "$NODE_ENV" 2>/dev/null; then
    grep '^NODE_PORT=' "$NODE_ENV" | head -n 1 | cut -d= -f2-
  else
    effective_node_port
  fi
}

prompt_node_port() {
  if [ -n "${NODE_PORT:-}" ] || [ "$YES" -eq 1 ] || [ "$DRY_RUN" -eq 1 ]; then
    return 0
  fi
  echo
  local input=""
  if [ -t 0 ]; then
    read -r -p "NODE 监听端口（Panel 连接用，默认 2222）: " input || input=""
  elif [ -r /dev/tty ]; then
    read -r -p "NODE 监听端口（Panel 连接用，默认 2222）: " input </dev/tty || input=""
  fi
  NODE_PORT="${input:-2222}"
  validate_port "$NODE_PORT"
}

confirm_install() {
  if [ "$YES" -eq 1 ] || [ "$DRY_RUN" -eq 1 ]; then
    return 0
  fi
  if [ ! -x "${PREFIX}/${BIN_NAME}" ] && [ ! -f "$NODE_ENV" ]; then
    return 0
  fi
  echo
  echo "检测到本机已安装 remnawave-node-lite。"
  echo "  1) 升级（保留 ${NODE_ENV}）"
  echo "  2) 全新安装（删除配置/日志后重装）"
  echo "  3) 取消"
  local choice=""
  read_tty choice "请选择 [1-3]: " || {
    echo "非交互环境请用: --yes 或 menu 选升级" >&2
    exit 1
  }
  case "$choice" in
    1) ;;
    2)
      if [ "$DRY_RUN" -eq 1 ]; then
        echo "[dry-run] 删除 ${ETC_DIR} ${LOG_DIR} ${DATA_DIR}"
      else
        rm -rf "$ETC_DIR" "$LOG_DIR" "$DATA_DIR"
        cleanup_runtime
        rm -f "${ETC_DIR}.bak."* 2>/dev/null || true
        echo "已清除旧配置，开始全新安装。"
      fi
      ;;
    *)
      echo "已取消。"
      exit 0
      ;;
  esac
}

update_node_port_in_env() {
  local port="$1"
  validate_port "$port"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] 更新 ${NODE_ENV} NODE_PORT=${port}"
    return 0
  fi
  if grep -q '^NODE_PORT=' "$NODE_ENV"; then
    sed -i "s/^NODE_PORT=.*/NODE_PORT=${port}/" "$NODE_ENV"
  else
    echo "NODE_PORT=${port}" >>"$NODE_ENV"
  fi
  echo "已设置 NODE_PORT=${port}"
}

detect_arch() {
  case "$(uname -m)" in
    x86_64|amd64) echo "amd64" ;;
    aarch64|arm64) echo "arm64" ;;
    *)
      echo "不支持的架构：$(uname -m)" >&2
      exit 1
      ;;
  esac
}

download_binary() {
  local arch="$1"
  local url="${RNL_RELEASE_BASE_URL}/remnanode-lite_linux_${arch}.tar.gz"
  local checksum_var="RNL_BINARY_SHA256_${arch^^}"
  checksum_var="${checksum_var//-/_}"
  local expected="${RNL_BINARY_SHA256:-${!checksum_var:-}}"
  if ! [[ "$expected" =~ ^[A-Fa-f0-9]{64}$ ]]; then
    echo "Missing reviewed RNL_BINARY_SHA256 for linux/${arch}." >&2
    exit 1
  fi
  local archive_name="remnanode-lite_linux_${arch}.tar.gz"
  local candidate_dir="${INSTALL_TMP}/candidate"

  step "下载 ${BIN_NAME} ${TAG} (linux/${arch})"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] curl -fsSL ${url}"
    echo "[dry-run] stage ${candidate_dir}/${BIN_NAME}"
    return 0
  fi

  mkdir -p "$candidate_dir"
  curl -fsSL "${url}" -o "${INSTALL_TMP}/${archive_name}"
  printf '%s  %s\n' "${expected,,}" "${INSTALL_TMP}/${archive_name}" | sha256sum -c -
  while IFS= read -r entry; do
    case "$entry" in
      /*|../*|*/../*|*/..) echo "Unsafe binary archive entry: $entry" >&2; exit 1 ;;
    esac
  done < <(tar -tzf "${INSTALL_TMP}/${archive_name}")
  tar --no-same-owner --no-same-permissions -xzf "${INSTALL_TMP}/${archive_name}" -C "$candidate_dir"
  test -f "${candidate_dir}/${BIN_NAME}"
  chmod 0755 "${candidate_dir}/${BIN_NAME}"
  "${candidate_dir}/${BIN_NAME}" version
}

activate_binary() {
  step "原子启用 ${BIN_NAME}"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] atomically replace ${PREFIX}/${BIN_NAME}"
    return 0
  fi
  if [ -e "${PREFIX}/${BIN_NAME}" ]; then
    BINARY_BACKUP="${INSTALL_TMP}/rollback/${BIN_NAME}"
    mkdir -p "$(dirname "$BINARY_BACKUP")"
    install -m 0755 "${PREFIX}/${BIN_NAME}" "$BINARY_BACKUP"
  fi
  local staged="${PREFIX}/.${BIN_NAME}.new.$$"
  install -m 0755 "${INSTALL_TMP}/candidate/${BIN_NAME}" "$staged"
  mv -f "$staged" "${PREFIX}/${BIN_NAME}"
  BINARY_ACTIVATED=1
}

install_nexttrace() {
  if [ "$SKIP_NEXTTRACE" -eq 1 ] || [ "$INSTALL_NEXTTRACE" -eq 0 ]; then
    echo "跳过 nexttrace-tiny 安装。"
    return 0
  fi

  step "安装 nexttrace-tiny (三网回程检测)"
  local arch asset expected
  arch="$(detect_arch)"
  case "$arch" in
    amd64) asset="nexttrace-tiny_linux_amd64"; expected="68b6a2210724a4b9439d9337ac69bf17fc7d662002a9a9dbdc5b96c1ab44ca26" ;;
    arm64) asset="nexttrace-tiny_linux_arm64"; expected="ce8fb581c2bd30a157aec4a38e5c0fa1c79eac3b761a978146267b6ae1c678e3" ;;
    *)
      echo "警告：不支持 ${arch} 架构的 nexttrace-tiny，三网回程检测将不可用。" >&2
      return 0
      ;;
  esac
  local url="https://github.com/nxtrace/NTrace-core/releases/download/${NEXTTRACE_TINY_VERSION}/${asset}"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] curl -fsSL ${url}"
    echo "[dry-run] verify ${expected} and install ${PREFIX}/nexttrace-tiny"
    return 0
  fi

  local staged="${PREFIX}/.nexttrace-tiny.new.$$"
  if ! curl -fsSL "$url" -o "$staged"; then
    rm -f "$staged"
    echo "警告：nexttrace-tiny 下载失败，三网回程检测将不可用；可稍后重新运行安装。" >&2
    return 0
  fi
  if ! printf '%s  %s\n' "$expected" "$staged" | sha256sum -c -; then
    rm -f "$staged"
    echo "警告：nexttrace-tiny 校验失败，未安装；三网回程检测将不可用。" >&2
    return 0
  fi
  chmod 0755 "$staged"
  mv -f "$staged" "${PREFIX}/nexttrace-tiny"
  echo "nexttrace-tiny 已安装：${PREFIX}/nexttrace-tiny"
}

install_xray() {
  if [ "$SKIP_XRAY" -eq 1 ] || [ "$INSTALL_XRAY" -eq 0 ]; then
    echo "跳过 rw-core 安装。"
    return 0
  fi

  step "安装 rw-core (Xray core)"
  local script_dir
  script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  if [ -f "${script_dir}/install-xray.sh" ]; then
    bash "${script_dir}/install-xray.sh"
  else
    echo "Verified installer bundle is missing scripts/install-xray.sh." >&2
    exit 1
  fi
}

setup_directories() {
  step "创建目录"
  run mkdir -p "$ETC_DIR" "$DATA_DIR" "$LOG_DIR"
  run chmod 0755 "$ETC_DIR" "$DATA_DIR" "$LOG_DIR"
}

print_debian_panel_address_hint() {
  local port="$1"
  local pub_ip=""
  pub_ip="$(ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n1 || true)"

  printf '\n-------- Panel 对接 --------\n  节点端口：%s\n' "$port"
  [ -z "$pub_ip" ] || printf '  检测到的公网 IP（参考）：%s\n' "$pub_ip"
  printf '  在 Panel 主机测试：nc -zv -w 5 <节点IP> %s\n  节点已就绪，systemd 会在重启后自动恢复。\n----------------------------\n' "$port"
}

setup_env_file() {
  step "配置 ${NODE_ENV}"
  local port
  port="$(effective_node_port)"
  validate_port "$port"

  if [ -f "$NODE_ENV" ]; then
    if [ "$PORT_EXPLICIT" -eq 1 ] || [ -n "${NODE_PORT:-}" ]; then
      update_node_port_in_env "$port"
    else
      echo "保留现有配置：${NODE_ENV}（NODE_PORT=$(configured_node_port)）"
    fi
    return 0
  fi

  local low_mem="${LOW_MEMORY:-0}"
  if [ "$LOW_MEMORY" -eq 1 ]; then
    low_mem=1
  fi

  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] 创建 ${NODE_ENV}"
    return 0
  fi

  render_env_template "$port" "$low_mem" "install-node.sh" >"$NODE_ENV"
  chmod 600 "$NODE_ENV"
  echo "已创建 ${NODE_ENV}"
}

setup_secret_file() {
  step "配置 Secret Key"

  if secret_configured; then
    if secret_from_env_file; then
      echo "保留现有 SECRET_KEY（${NODE_ENV}）"
    else
      echo "保留现有 Secret Key：${SECRET_FILE}"
    fi
    return 0
  fi

  if [ -n "$SECRET_FILE_ARG" ]; then
    if [ ! -f "$SECRET_FILE_ARG" ]; then
      echo "找不到 --secret-file 指定路径：${SECRET_FILE_ARG}" >&2
      exit 1
    fi
    write_secret_from_source "$SECRET_FILE_ARG"
    echo "已从文件导入 Secret Key（SECRET_KEY_FILE 模式）。"
    return 0
  fi

  prompt_secret_key
}

install_systemd() {
  step "安装 systemd 服务"
  local script_dir
  script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] 安装 ${UNIT}"
    return 0
  fi

  if [ -f "${script_dir}/../deploy/remnawave-node.service" ]; then
    if [ -e "$UNIT" ]; then
      UNIT_BACKUP="${INSTALL_TMP}/rollback/remnawave-node.service"
      mkdir -p "$(dirname "$UNIT_BACKUP")"
      install -m 0644 "$UNIT" "$UNIT_BACKUP"
    fi
    local staged="${UNIT}.new.$$"
    install -m 0644 "${script_dir}/../deploy/remnawave-node.service" "$staged"
    mv -f "$staged" "$UNIT"
    UNIT_ACTIVATED=1
  else
    echo "Verified installer bundle is missing deploy/remnawave-node.service." >&2
    exit 1
  fi

  systemctl daemon-reload
  systemctl enable remnawave-node.service
}

rollback_activation() {
  echo "候选版本启动失败，恢复先前安装。" >&2
  if [ "$DRY_RUN" -eq 1 ]; then
    return 0
  fi
  if [ "$BINARY_ACTIVATED" -eq 1 ]; then
    if [ -n "$BINARY_BACKUP" ] && [ -f "$BINARY_BACKUP" ]; then
      install -m 0755 "$BINARY_BACKUP" "${PREFIX}/${BIN_NAME}"
    else
      rm -f "${PREFIX}/${BIN_NAME}"
    fi
  fi
  if [ "$UNIT_ACTIVATED" -eq 1 ]; then
    if [ -n "$UNIT_BACKUP" ] && [ -f "$UNIT_BACKUP" ]; then
      install -m 0644 "$UNIT_BACKUP" "$UNIT"
    else
      rm -f "$UNIT"
    fi
  fi
  systemctl daemon-reload || true
  if [ -n "$BINARY_BACKUP" ] && [ -f "$BINARY_BACKUP" ]; then
    systemctl restart remnawave-node.service || true
  else
    systemctl disable --now remnawave-node.service 2>/dev/null || true
  fi
  BINARY_ACTIVATED=0
  UNIT_ACTIVATED=0
}

install_helpers() {
  step "安装日志辅助命令"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] xlogs / xerrors"
    return 0
  fi

  cat >/usr/local/bin/xlogs <<'EOF'
#!/bin/sh
exec tail -n +1 -f /var/log/remnanode/xray.out.log
EOF
  cat >/usr/local/bin/xerrors <<'EOF'
#!/bin/sh
exec tail -n +1 -f /var/log/remnanode/xray.err.log
EOF
  chmod +x /usr/local/bin/xlogs /usr/local/bin/xerrors
}

start_service() {
  if ! secret_configured; then
    echo "⚠ Secret Key 未配置，跳过启动服务。"
    echo "  请编辑 ${NODE_ENV} 填入 NODE_PORT 与 SECRET_KEY 后：systemctl restart remnawave-node"
    return 0
  fi

  step "启动 remnawave-node 服务"
  if [ "$DRY_RUN" -eq 1 ]; then
    echo "[dry-run] systemctl restart remnawave-node"
    return 0
  fi

  systemctl restart remnawave-node.service
  sleep 1
  systemctl --no-pager status remnawave-node.service || true
}

verify_or_rollback() {
  local port="$1"
  if ! verify_service_listening "$port"; then
    rollback_activation
    return 1
  fi
  if [ -n "$BINARY_BACKUP" ] && [ -f "$BINARY_BACKUP" ]; then
    install -m 0755 "$BINARY_BACKUP" "${PREFIX}/${BIN_NAME}.bak.$(date +%Y%m%d%H%M%S)"
  fi
}

stop_and_remove_systemd() {
  step "停止并移除 systemd 服务"
  run systemctl disable --now remnawave-node.service 2>/dev/null || true
  run rm -f "$UNIT"
  if [ "$DRY_RUN" -eq 0 ]; then
    systemctl daemon-reload
  fi
}

do_uninstall() {
  require_root
  redirect_alpine
  require_debian
  require_command systemctl
  stop_and_remove_systemd
  cleanup_runtime
  run rm -f "${PREFIX}/${BIN_NAME}" "${PREFIX}/xlogs" "${PREFIX}/xerrors"
  if [ "${UNINSTALL_MODE:-keep}" = "full" ]; then
    run rm -rf "$ETC_DIR" "$LOG_DIR" "$DATA_DIR" /usr/local/share/xray /usr/local/share/asn
    run rm -f /usr/local/bin/rw-core /usr/local/bin/xray /usr/local/bin/xray-custom
  else
    echo "保留配置与 rw-core：${ETC_DIR}"
  fi
  echo "卸载完成。"
}

do_upgrade() {
  require_root
  redirect_alpine
  require_debian
  require_command curl
  require_command systemctl
  require_command sha256sum
  require_command tar
  require_command ss
  if [ "$DRY_RUN" -eq 0 ] && [ ! -x "${PREFIX}/${BIN_NAME}" ]; then
    echo "未检测到已安装的 ${BIN_NAME}，请先使用 --install。" >&2
    exit 1
  fi
  INSTALL_TMP="$(mktemp -d)"
  local arch port
  arch="$(detect_arch)"
  port="$(configured_node_port)"
  validate_port "$port"
  download_binary "$arch"
  install_nexttrace
  install_systemd
  activate_binary
  start_service
  verify_or_rollback "$port"
  echo "升级完成：$("${PREFIX}/${BIN_NAME}" version 2>/dev/null || true)"
}

main() {
  require_root
  if [ -z "$ACTION" ]; then
    show_menu
  fi
  dispatch_action
}

do_install() {
  require_root
  redirect_alpine
  require_debian
  require_command curl
  require_command systemctl
  require_command apt-get

  install_dependencies
  require_command sha256sum
  require_command tar
  require_command unzip
  require_command ip
  require_command vnstat
  require_command ss

  INSTALL_TMP="$(mktemp -d)"
  local arch
  arch="$(detect_arch)"

	confirm_install
	setup_directories
  print_pre_install_panel_hint
  download_binary "$arch"
  install_xray
  install_nexttrace
  setup_vnstat
  install_geo_extra_files
  prompt_node_port
  setup_env_file
  ensure_internal_socket_in_env
  setup_secret_file
  install_systemd
  install_helpers
  activate_binary
  start_service
  if secret_configured; then
    verify_or_rollback "$(configured_node_port)"
  fi
  print_debian_panel_address_hint "$(configured_node_port)"

  echo
  echo "安装完成。"
  echo "  二进制：  ${PREFIX}/${BIN_NAME}"
  echo "  环境配置：${NODE_ENV}"
  echo "  监听端口：$(configured_node_port)（Panel 须填相同端口）"
  echo "  配置文件：${NODE_ENV}（NODE_PORT + SECRET_KEY）"
  echo "  日志：    journalctl -u remnawave-node -f"
  echo "  Xray：    xlogs / xerrors"
  echo "  管理：    再次运行 install-node.sh 可升级或卸载"
  if ! secret_configured; then
    print_env_config_hint "sudo systemctl restart remnawave-node"
  fi
}

main "$@"

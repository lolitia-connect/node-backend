#!/bin/bash

red='\033[0;31m'
green='\033[0;32m'
yellow='\033[0;33m'
plain='\033[0m'

node_dir=/usr/local/PPanel-node
config_dir=/etc/PPanel-node
manager=/usr/bin/ppnode

# check root
[[ $EUID -ne 0 ]] && echo -e "${red}错误：${plain} 必须使用root用户运行此脚本！\n" && exit 1

# check os
release=""
if [[ -f /etc/os-release ]] && grep -Eqi '^[[:space:]]*(ID|ID_LIKE)=.*(sles|suse|opensuse)' /etc/os-release; then
    release="suse"
elif [[ -f /etc/SuSE-release ]]; then
    release="suse"
elif [[ -f /etc/redhat-release ]]; then
    release="centos"
elif cat /etc/issue | grep -Eqi "alpine"; then
    release="alpine"
elif cat /etc/issue | grep -Eqi "debian"; then
    release="debian"
elif cat /etc/issue | grep -Eqi "ubuntu"; then
    release="ubuntu"
elif cat /etc/issue | grep -Eqi "suse linux|sles"; then
    release="suse"
elif cat /etc/issue | grep -Eqi "centos|red hat|redhat|rocky|alma|oracle linux"; then
    release="centos"
elif cat /proc/version | grep -Eqi "debian"; then
    release="debian"
elif cat /proc/version | grep -Eqi "ubuntu"; then
    release="ubuntu"
elif cat /proc/version | grep -Eqi "suse|sles"; then
    release="suse"
elif cat /proc/version | grep -Eqi "centos|red hat|redhat|rocky|alma|oracle linux"; then
    release="centos"
elif cat /proc/version | grep -Eqi "arch"; then
    release="arch"
else
    echo -e "${red}未检测到系统版本，请联系脚本作者！${plain}\n" && exit 1
fi

########################
# 参数解析
########################
VERSION_ARG=""
API_HOST_ARG=""
SERVER_ID_ARG=""
SECRET_KEY_ARG=""

parse_args() {
    while [[ $# -gt 0 ]]; do
        case "$1" in
            --api-host)
                API_HOST_ARG="$2"; shift 2 ;;
            --server-id)
                SERVER_ID_ARG="$2"; shift 2 ;;
            --secret-key)
                SECRET_KEY_ARG="$2"; shift 2 ;;
            -h|--help)
                echo "用法: $0 [版本号] [--api-host URL] [--server-id ID] [--secret-key KEY]"
                exit 0 ;;
            --*)
                echo "未知参数: $1"; exit 1 ;;
            *)
                # 兼容第一个位置参数作为版本号
                if [[ -z "$VERSION_ARG" ]]; then
                    VERSION_ARG="$1"; shift
                else
                    shift
                fi ;;
        esac
    done
}

arch=$(uname -m)

if [[ $arch == "x86_64" || $arch == "x64" || $arch == "amd64" ]]; then
    arch="64"
elif [[ $arch == "aarch64" || $arch == "arm64" ]]; then
    arch="arm64-v8a"
elif [[ $arch == "s390x" ]]; then
    arch="s390x"
else
    arch="64"
    echo -e "${red}检测架构失败，使用默认架构: ${arch}${plain}"
fi

if [ "$(getconf WORD_BIT)" != '32' ] && [ "$(getconf LONG_BIT)" != '64' ] ; then
    echo "本软件不支持 32 位系统(x86)，请使用 64 位系统(x86_64)，如果检测有误，请联系作者"
    exit 2
fi

# os version
if [[ -f /etc/os-release ]]; then
    os_version=$(awk -F'[= ."]' '/VERSION_ID/{print $3}' /etc/os-release)
fi
if [[ -z "$os_version" && -f /etc/lsb-release ]]; then
    os_version=$(awk -F'[= ."]+' '/DISTRIB_RELEASE/{print $2}' /etc/lsb-release)
fi

if [[ x"${release}" == x"centos" ]]; then
    if [[ ${os_version} -le 6 ]]; then
        echo -e "${red}请使用 CentOS 7 或更高版本的系统！${plain}\n" && exit 1
    fi
    if [[ ${os_version} -eq 7 ]]; then
        echo -e "${red}注意： CentOS 7 无法使用hysteria1/2协议！${plain}\n"
    fi
elif [[ x"${release}" == x"suse" ]]; then
    if [[ ${os_version} -lt 12 ]]; then
        echo -e "${red}请使用 SLES 12 或更高版本的系统！${plain}\n" && exit 1
    fi
elif [[ x"${release}" == x"ubuntu" ]]; then
    if [[ ${os_version} -lt 16 ]]; then
        echo -e "${red}请使用 Ubuntu 16 或更高版本的系统！${plain}\n" && exit 1
    fi
elif [[ x"${release}" == x"debian" ]]; then
    if [[ ${os_version} -lt 8 ]]; then
        echo -e "${red}请使用 Debian 8 或更高版本的系统！${plain}\n" && exit 1
    fi
fi

install_base() {
    need_install_apt() {
        local packages=("$@")
        local missing=()
        
        # 批量检查已安装的包
        local installed_list=$(dpkg-query -W -f='${Package}\n' 2>/dev/null | sort)
        
        for p in "${packages[@]}"; do
            if ! echo "$installed_list" | grep -q "^${p}$"; then
                missing+=("$p")
            fi
        done
        
        if [[ ${#missing[@]} -gt 0 ]]; then
            echo "安装缺失的包: ${missing[*]}"
            apt-get update -y >/dev/null 2>&1
            DEBIAN_FRONTEND=noninteractive apt-get install -y "${missing[@]}" >/dev/null 2>&1
        fi
    }

    need_install_yum() {
        local packages=("$@")
        local missing=()
        
        # 批量检查已安装的包
        local installed_list=$(rpm -qa --qf '%{NAME}\n' 2>/dev/null | sort)
        
        for p in "${packages[@]}"; do
            if ! echo "$installed_list" | grep -q "^${p}$"; then
                missing+=("$p")
            fi
        done
        
        if [[ ${#missing[@]} -gt 0 ]]; then
            echo "安装缺失的包: ${missing[*]}"
            yum install -y "${missing[@]}" >/dev/null 2>&1
        fi
    }

    need_install_zypper() {
        local packages=("$@")
        local missing=()

        # SLES 使用 zypper，包名与 RPM 数据库中的名称保持一致
        local installed_list=$(rpm -qa --qf '%{NAME}\n' 2>/dev/null | sort)

        for p in "${packages[@]}"; do
            if ! echo "$installed_list" | grep -q "^${p}$"; then
                missing+=("$p")
            fi
        done

        if [[ ${#missing[@]} -gt 0 ]]; then
            echo "安装缺失的包: ${missing[*]}"
            zypper --non-interactive --no-gpg-checks install --auto-agree-with-licenses "${missing[@]}" >/dev/null 2>&1
        fi
    }

    need_install_apk() {
        local packages=("$@")
        local missing=()
        
        # 批量检查已安装的包
        local installed_list=$(apk info 2>/dev/null | sort)
        
        for p in "${packages[@]}"; do
            if ! echo "$installed_list" | grep -q "^${p}$"; then
                missing+=("$p")
            fi
        done
        
        if [[ ${#missing[@]} -gt 0 ]]; then
            echo "安装缺失的包: ${missing[*]}"
            apk add --no-cache "${missing[@]}" >/dev/null 2>&1
        fi
    }

    # 一次性安装所有必需的包
    if [[ x"${release}" == x"centos" ]]; then
        # 检查并安装 epel-release
        if ! rpm -q epel-release >/dev/null 2>&1; then
            echo "安装 EPEL 源..."
            yum install -y epel-release >/dev/null 2>&1
        fi
        need_install_yum wget curl unzip tar cronie socat ca-certificates
        update-ca-trust force-enable >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"suse" ]]; then
        need_install_zypper wget curl unzip tar cronie socat ca-certificates
        update-ca-certificates >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"alpine" ]]; then
        need_install_apk wget curl unzip tar socat ca-certificates
        update-ca-certificates >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"debian" ]]; then
        need_install_apt wget curl unzip tar cron socat ca-certificates
        update-ca-certificates >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"ubuntu" ]]; then
        need_install_apt wget curl unzip tar cron socat ca-certificates
        update-ca-certificates >/dev/null 2>&1 || true
    elif [[ x"${release}" == x"arch" ]]; then
        echo "更新包数据库..."
        pacman -Sy --noconfirm >/dev/null 2>&1
        # --needed 会跳过已安装的包，非常高效
        echo "安装必需的包..."
        pacman -S --noconfirm --needed wget curl unzip tar cronie socat ca-certificates >/dev/null 2>&1
    fi
}

check_status() {
    if [[ $release == alpine ]]; then
        service PPanel-node status >/dev/null 2>&1
    else
        systemctl is-active --quiet PPanel-node
    fi
}

restart_ppnode() {
    if [[ $release == alpine ]]; then
        service PPanel-node restart || return 1
    else
        systemctl restart PPanel-node || return 1
    fi
    sleep 2
    check_status
}

start_update() {
    local remaining=120
    : > "$stage/probe" || return 1
    restart_attempted=true
    restart_ppnode || return 1
    # 旧版本只支持服务状态检查。新版本启动时接收探针，所有监听启动后才确认就绪。
    [[ -f $stage/probe ]] && return 0
    while [[ ! -f $stage/ready ]]; do
        (( remaining-- > 0 )) || return 1
        sleep 1
        check_status || return 1
    done
}

generate_ppnode_config() {
        local api_host="$1"
        local server_id="$2"
        local secret_key="$3"

        cat > "$config_dir/config.yml" <<EOF || return 1
Log:
  # 日志等级，可选: debug, info, warn(warning), error
  Level: warn
  # 日志输出位置，可以是文件路径，留空时使用 "stdout"（标准输出）
  Output: 
  # 访问日志路径，例如logs/access.log，写none时关闭访问日志
  Access: none

Api:
  # 后端 API 地址，例如 "https://api.example.com"
  ApiHost: ${api_host}
  # 服务器唯一标识
  ServerID: ${server_id}
  # 通讯密钥，用于验证请求合法性
  SecretKey: ${secret_key}
  # 请求超时时间（单位：秒）
  Timeout: 30
  # ACME 账户通知邮箱；使用 dns/http 自动签发证书时建议填写
  ACMEEmail:
  # 可选 ACME Directory URL，例如 Pebble 或 Let's Encrypt staging
  ACMECADirURL:
EOF
        echo -e "${green}PPanel-node 配置文件生成完成,正在重新启动服务${plain}"
        restart_ppnode || return 1
        echo -e "${green}PPanel-node 重启成功${plain}"
}

download() {
    curl -fsSL --proto '=https' --connect-timeout 15 --max-time 300 -o "$2" "$1"
}

prepare_release() {
    local tag=$1 path=latest/download url expected actual file
    if [[ -n $tag ]]; then
        [[ $tag =~ ^[a-zA-Z0-9][a-zA-Z0-9._+-]*$ ]] || return 1
        path="download/$tag"
    fi
    url="https://github.com/lolitia-connect/node-backend/releases/$path/ppanel-node-linux-$arch.zip"
    echo "正在下载并校验 PPanel-node ${tag:-最新版本} ..."
    download "$url" "$stage/release.zip" || return 1
    download "$url.dgst" "$stage/release.dgst" || return 1
    expected=$(awk '/^SHA(2-)?256=/ {print $2}' "$stage/release.dgst") || return 1
    actual=$(sha256sum < "$stage/release.zip") || return 1
    if [[ -z $expected || $expected != "${actual%% *}" ]]; then
        echo '发布包 SHA-256 校验失败' >&2
        return 1
    fi
    for file in ppnode geoip.dat geosite.dat; do
        unzip -p "$stage/release.zip" "$file" > "$stage/$file" || return 1
        [[ -s $stage/$file ]] || return 1
    done
    for file in LICENSE README.md config.yml; do
        if unzip -Z1 "$stage/release.zip" "$file" >/dev/null 2>&1; then
            unzip -p "$stage/release.zip" "$file" > "$stage/$file" || return 1
        fi
    done
    chmod 755 "$stage/ppnode" || return 1
    # 旧服务可能仍在运行。版本检查只用一个 Go 调度器，不额外启动命令替换子进程。
    if ! GOMAXPROCS=1 timeout 15 "$stage/ppnode" version >"$stage/version" 2>"$stage/version.err"; then
        if grep -q 'failed to create new OS thread' "$stage/version.err"; then
            echo '版本检查无法创建线程。请检查容器的 pids.current、pids.max 和 ulimit -u；旧服务仍在运行时也会占用线程配额。' >&2
        else
            cat "$stage/version.err" >&2
        fi
        return 1
    fi
    last_version=$(awk '$1 == "PPanel-node" {print $2; exit}' "$stage/version")
    [[ -n $last_version && ( -z $tag || $last_version == "$tag" ) ]] || return 1

    cp "$stage/geoip.dat" "$stage/geosite.dat" "$data_stage/" || return 1
    download https://raw.githubusercontent.com/lolitia-connect/node-backend/master/scripts/ppnode.sh "$manager_stage/ppnode" || return 1
    grep -q '^#!/bin/bash' "$manager_stage/ppnode" && bash -n "$manager_stage/ppnode" && chmod 755 "$manager_stage/ppnode"
}

# 暂存文件和备份都在目标文件所在的文件系统，切换时不会出现路径缺失的窗口。
publish_file() {
    local src=$1 dst=$2
    if [[ -e $dst || -L $dst ]]; then
        [[ -f $dst ]] && ln "$dst" "$src.previous" || return 1
    fi
    sources+=("$src")
    targets+=("$dst")
    mv -f "$src" "$dst"
}

finish_install() {
    local i src dst failed=false
    trap '' HUP INT TERM
    if ! $committed && (( ${#sources[@]} )); then
        for ((i=${#sources[@]}-1; i>=0; i--)); do
            src=${sources[i]}
            dst=${targets[i]}
            [[ -e $src ]] && continue
            if [[ -e $src.previous || -L $src.previous ]]; then
                mv -f "$src.previous" "$dst" || failed=true
            else
                rm -f -- "$dst" || failed=true
            fi
        done
        if $failed; then
            echo "回滚未完成，备份已保留：$stage $data_stage $manager_stage" >&2
            return 1
        fi
        if $restart_attempted; then
            echo '已恢复原文件，正在重启旧版本' >&2
            restart_ppnode || echo '旧版本重启失败，请检查 ppnode log' >&2
        fi
    fi
    rm -rf -- "$stage" "$data_stage" "$manager_stage"
}

install_ppnode() {
    local stage="$node_dir/ppnode.installing" data_stage='' manager_stage='' last_version file
    local upgrading=false running=false committed=false restart_attempted=false
    local -a sources=() targets=()
    mkdir -p "$node_dir" "$config_dir" || exit 1
    if ! mkdir -m 700 "$stage"; then
        echo "无法创建更新目录，请检查是否正在更新：$stage" >&2
        exit 1
    fi
    trap finish_install EXIT
    trap 'exit 1' HUP INT TERM
    if [[ -e $node_dir/ppnode.update.json || -e $node_dir/ppnode.previous ]]; then
        echo '服务端下发的更新尚未完成，请稍后再试' >&2
        exit 1
    fi
    data_stage=$(mktemp -d "$config_dir/.ppnode.XXXXXX") || exit 1
    manager_stage=$(mktemp -d "${manager%/*}/.ppnode.XXXXXX") || exit 1
    if ! prepare_release "$1"; then
        echo '下载或校验 PPanel-node 失败，未更改现有安装' >&2
        exit 1
    fi

    if [[ -f $node_dir/ppnode ]]; then
        upgrading=true
        if check_status; then
            running=true
        elif [[ $? != 3 ]]; then
            echo '无法确认原服务状态，已取消更新' >&2
            exit 1
        fi
    fi
    for file in LICENSE README.md; do
        if [[ -s $stage/$file ]]; then
            publish_file "$stage/$file" "$node_dir/$file" || exit 1
        fi
    done
    for file in geoip.dat geosite.dat; do
        publish_file "$stage/$file" "$node_dir/$file" || exit 1
        publish_file "$data_stage/$file" "$config_dir/$file" || exit 1
    done
    publish_file "$stage/ppnode" "$node_dir/ppnode" || exit 1
    if $running && ! start_update; then
        echo '新版本未能启动，正在回滚' >&2
        exit 1
    fi
    publish_file "$manager_stage/ppnode" "$manager" || exit 1
    if $upgrading; then
        committed=true
        echo -e "${green}PPanel-node ${last_version} 更新完成${plain}"
        exit 0
    fi

    if [[ x"${release}" == x"alpine" ]]; then
        cat <<EOF > /etc/init.d/PPanel-node || exit 1
#!/sbin/openrc-run

name="PPanel-node"
description="PPanel-node"

command="/usr/local/PPanel-node/ppnode"
command_args="server"
command_user="root"

pidfile="/run/ppnode.pid"
command_background="yes"

depend() {
        need net
}
EOF
        chmod +x /etc/init.d/PPanel-node || exit 1
        rc-update add PPanel-node default || exit 1
    else
        cat <<EOF > /etc/systemd/system/PPanel-node.service || exit 1
[Unit]
Description=PPanel-node Service
After=network.target nss-lookup.target
Wants=network.target

[Service]
User=root
Group=root
Type=simple
LimitAS=infinity
LimitRSS=infinity
LimitCORE=infinity
LimitNOFILE=999999
WorkingDirectory=/usr/local/PPanel-node/
ExecStart=/usr/local/PPanel-node/ppnode server
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
EOF
        systemctl daemon-reload || exit 1
        systemctl enable PPanel-node || exit 1
    fi
    committed=true
    echo -e "${green}PPanel-node ${last_version}${plain} 安装完成，已设置开机自启"

    if [[ ! -f $config_dir/config.yml ]]; then
        # 如果通过 CLI 传入了完整参数，则直接生成配置并跳过交互
        if [[ -n "$API_HOST_ARG" && -n "$SERVER_ID_ARG" && -n "$SECRET_KEY_ARG" ]]; then
            generate_ppnode_config "$API_HOST_ARG" "$SERVER_ID_ARG" "$SECRET_KEY_ARG" || exit 1
            echo -e "${green}已根据参数生成 /etc/PPanel-node/config.yml${plain}"
            first_install=false
        else
            if [[ -s $stage/config.yml ]]; then
                cp "$stage/config.yml" "$config_dir/" || exit 1
            fi
            first_install=true
        fi
    else
        restart_ppnode || exit 1
        first_install=false
    fi

    echo "------------------------------------------"
    echo "PPanel-node 管理脚本使用方法: "
    echo "------------------------------------------"
    echo "ppnode              - 显示管理菜单 (功能更多)"
    echo "ppnode start        - 启动 PPanel-node"
    echo "ppnode stop         - 停止 PPanel-node"
    echo "ppnode restart      - 重启 PPanel-node"
    echo "ppnode status       - 查看 PPanel-node 状态"
    echo "ppnode enable       - 设置 PPanel-node 开机自启"
    echo "ppnode disable      - 取消 PPanel-node 开机自启"
    echo "ppnode log          - 查看 PPanel-node 日志"
    echo "ppnode generate     - 生成 PPanel-node 配置文件"
    echo "ppnode update       - 更新 PPanel-node"
    echo "ppnode update <tag> - 安装 PPanel-node 指定版本"
    echo "ppnode update_shell - 更新管理脚本"
    echo "ppnode install      - 安装 PPanel-node"
    echo "ppnode uninstall    - 卸载 PPanel-node"
    echo "ppnode version      - 查看 PPanel-node 版本"
    echo "------------------------------------------"

    if [[ $first_install == true ]]; then
        read -rp "检测到你为第一次安装 PPanel-node，是否自动生成 /etc/PPanel-node/config.yml？(y/n): " if_generate
        if [[ "$if_generate" =~ ^[Yy]$ ]]; then
            # 交互式收集参数，提供示例默认值
            read -rp "面板API地址[格式: https://example.com/]: " api_host
            api_host=${api_host:-https://example.com/}
            read -rp "服务器ID: " server_id
            server_id=${server_id:-1}
            read -rp "通讯密钥: " secret_key

            # 生成配置文件（覆盖可能从包中复制的模板）
            generate_ppnode_config "$api_host" "$server_id" "$secret_key"
        else
            echo "${green}已跳过自动生成配置。如需后续生成，可执行: ppnode generate${plain}"
        fi
    fi
    # 在局部变量仍有效时执行 EXIT 清理，不再为整个安装流程保留一个子进程。
    exit $?
}

parse_args "$@"
if [[ ! -f $node_dir/ppnode ]]; then
    echo -e "${green}开始安装${plain}"
    install_base
fi
install_ppnode "$VERSION_ARG"

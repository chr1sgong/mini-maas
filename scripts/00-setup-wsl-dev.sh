#!/usr/bin/env bash
# ==============================================================================
# WSL2 (Ubuntu) 本地开发环境一键初始化脚本
#
# 目标：在一台刚重装的 WSL2 环境中，幂等地补齐 mini-maas 开发与测试所需的全部前置工具：
#   1) 基础编译与命令行工具（make / gcc / jq / curl / gnupg）
#   2) Go 工具链（默认 1.27.4，满足 gateway/operator go.mod >= 1.26.0）
#   3) uv + 仓库独立 Python 3.12 虚拟环境（避免系统 Python 版本冲突）
#   4) 原生 Linux Docker Engine（含 buildx，用于本地构建服务镜像）
#   5) nvidia-container-toolkit（提供 nvidia-ctk，供 Docker 与后续 k3s 挂载 GPU）
#
# 用法：
#   bash scripts/00-setup-wsl-dev.sh
#   GO_VERSION=1.27.4 bash scripts/00-setup-wsl-dev.sh
#
# 执行完毕后请让 PATH 和 docker 用户组生效（新开终端或执行 source ~/.bashrc && newgrp docker），
# 然后依次运行集群与 GPU 接入脚本：
#   bash scripts/10-install-k3s.sh
#   bash scripts/11-gpu-runtime.sh
#   bash scripts/12-verify-gpu.sh
# ==============================================================================

# -e: 任一命令失败立即退出；-u: 使用未定义变量报错；-o pipefail: 管道中任一环节失败即算失败
set -euo pipefail

# 定位仓库根目录（无论从哪个工作目录执行脚本，路径都准确）
REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
GO_VERSION="${GO_VERSION:-1.27.4}"
# 自动识别 CPU 架构（amd64/arm64）与 Ubuntu 发行版代号（如 noble / resolute），供 apt 源与 Go 包下载复用
ARCH="$(dpkg --print-architecture)"
CODENAME="$(. /etc/os-release && echo "${VERSION_CODENAME}")"

log() { printf '\n==> %s\n' "$1"; }

# 幂等写入工具：只有目标文件里还不存在完全相同的这一行时才追加，避免重复执行污染 ~/.bashrc
append_line_once() {
  local line="$1"
  local file="$2"
  touch "$file"
  if ! grep -Fqx "$line" "$file"; then
    printf '%s\n' "$line" >> "$file"
  fi
}

# ------------------------------------------------------------------------------
# Step 0: 前置环境检查（只读诊断，不改系统状态）
# ------------------------------------------------------------------------------
log "0. 前置检查 (OS=${CODENAME}, ARCH=${ARCH})"

# k3s 和原生 Docker Engine 都以 systemd 服务方式运行，必须确认 WSL2 已启用 systemd
if command -v systemctl >/dev/null 2>&1; then
  state="$(systemctl is-system-running || true)"
  echo "systemd 状态: ${state}"
  if [ "$state" != "running" ] && [ "$state" != "degraded" ]; then
    echo "警告: systemd 未正常运行，请确认 /etc/wsl.conf 已开启 systemd=true 并在宿主机执行 wsl --shutdown"
  fi
fi

# WSL2 通过 Windows 宿主机驱动直接穿透 GPU，不需要也不应该在 WSL 内安装 Linux NVIDIA 驱动；
# 只要 /usr/lib/wsl/lib/nvidia-smi 能识别到显卡即可
if command -v nvidia-smi >/dev/null 2>&1; then
  echo "GPU 检测: $(nvidia-smi --query-gpu=name,memory.total,driver_version --format=csv,noheader)"
else
  echo "提示: 未检测到 nvidia-smi（如在无 GPU 机器上可忽略）"
fi

# 在脚本开头预先做一次 sudo 认证并刷新缓存，避免后面各步骤频繁中断等待密码
sudo -v

# ------------------------------------------------------------------------------
# Step 1: 安装基础编译与命令行工具
#   - build-essential: 提供 make / gcc，供根 Makefile、operator Makefile 与 CGO/测试使用
#   - ca-certificates / curl / gnupg / lsb-release: 后续配置 HTTPS apt 源与验证 GPG 公钥必需
#   - jq: 方便后续脚本解析 JSON（如 run.json、kubectl 输出、网关配置等）
# ------------------------------------------------------------------------------
log "1. 安装基础编译与命令行工具"
sudo apt-get update -y
sudo apt-get install -y --no-install-recommends \
  build-essential \
  ca-certificates \
  curl \
  gnupg \
  jq \
  lsb-release

# ------------------------------------------------------------------------------
# Step 2: 安装 Go 工具链
#   - Ubuntu 官方 apt 源里的 Go 通常落后数个大版本，因此直接从 go.dev 下载官方二进制包解压到 /usr/local/go
#   - 通过对比当前版本号实现幂等：已安装目标版本时直接跳过下载
#   - 同时把 /usr/local/go/bin 和 $HOME/go/bin 写入 ~/.bashrc，确保 kubebuilder/go install 工具可用
# ------------------------------------------------------------------------------
log "2. 安装 Go ${GO_VERSION}"
need_go=1
if [ -x /usr/local/go/bin/go ]; then
  current_go="$(/usr/local/go/bin/go version | awk '{print $3}' | sed 's/^go//')"
  if [ "$current_go" = "$GO_VERSION" ]; then
    echo "Go ${GO_VERSION} 已安装，跳过"
    need_go=0
  fi
fi

if [ "$need_go" -eq 1 ]; then
  go_tar="/tmp/go${GO_VERSION}.linux-${ARCH}.tar.gz"
  curl -fL "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz" -o "$go_tar"
  # 官方建议升级前先清空旧的 /usr/local/go，防止旧版本残留文件导致标准库冲突
  sudo rm -rf /usr/local/go
  sudo tar -C /usr/local -xzf "$go_tar"
  rm -f "$go_tar"
fi

export PATH="/usr/local/go/bin:${HOME}/go/bin:${PATH}"
append_line_once 'export PATH="/usr/local/go/bin:$HOME/go/bin:$PATH"' "${HOME}/.bashrc"
go version

# ------------------------------------------------------------------------------
# Step 3: 安装 uv 并初始化仓库 Python 虚拟环境
#   - uv 会自动按仓库根目录 .python-version (3.12) 下载独立 Python 解释器并按 uv.lock 建 .venv
#   - 这样既不污染系统 Python，也避免 Ubuntu 26.04 默认 Python 3.14 与部分依赖包版本冲突
# ------------------------------------------------------------------------------
log "3. 安装 uv 并初始化仓库 Python 环境"
if ! command -v uv >/dev/null 2>&1 && [ ! -x "${HOME}/.local/bin/uv" ]; then
  curl -LsSf https://astral.sh/uv/install.sh | sh
fi
export PATH="${HOME}/.local/bin:${PATH}"
append_line_once 'export PATH="$HOME/.local/bin:$PATH"' "${HOME}/.bashrc"
uv --version

(cd "$REPO_ROOT" && uv sync)
echo "venv Python: $("${REPO_ROOT}/.venv/bin/python" --version)"

# ------------------------------------------------------------------------------
# Step 4: 安装原生 Linux Docker Engine（不依赖 Windows Docker Desktop）
#   - 配置 Docker 官方 GPG 公钥与 apt 源，安装 docker-ce + buildx 插件（多阶段/缓存构建必需）
#   - 通过 systemd 启动 docker.service 并设为随 WSL 启动自启
#   - 将当前用户加入 docker 组，避免每次执行 docker build / docker save 都要加 sudo
# ------------------------------------------------------------------------------
log "4. 安装原生 Linux Docker Engine"
if command -v docker >/dev/null 2>&1; then
  echo "Docker 已安装: $(docker --version)"
else
  sudo install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg | sudo gpg --dearmor --yes -o /etc/apt/keyrings/docker.gpg
  sudo chmod a+r /etc/apt/keyrings/docker.gpg

  printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu %s stable\n' \
    "$ARCH" "$CODENAME" | sudo tee /etc/apt/sources.list.d/docker.list >/dev/null

  sudo apt-get update -y
  sudo apt-get install -y \
    docker-ce \
    docker-ce-cli \
    containerd.io \
    docker-buildx-plugin \
    docker-compose-plugin
fi

sudo systemctl enable --now docker
if ! id -nG "$USER" | grep -qw docker; then
  sudo usermod -aG docker "$USER"
  echo "已将用户 ${USER} 加入 docker 组（重开终端或执行 newgrp docker 后免 sudo 使用）"
fi

# ------------------------------------------------------------------------------
# Step 5: 安装 nvidia-container-toolkit 并接入 Docker
#   - 提供 nvidia-ctk 命令行工具：
#       1) 本步骤用来给 Docker 注册 nvidia container runtime，便于直接用 docker 测 GPU；
#       2) 后续 scripts/11-gpu-runtime.sh 会继续调用 nvidia-ctk 把同一套 runtime 注入 k3s containerd
# ------------------------------------------------------------------------------
log "5. 安装 nvidia-container-toolkit"
if command -v nvidia-ctk >/dev/null 2>&1; then
  echo "nvidia-ctk 已安装: $(nvidia-ctk --version | head -n 1)"
else
  sudo install -m 0755 -d /usr/share/keyrings
  curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey \
    | sudo gpg --dearmor --yes -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg

  # 给每条仓库地址自动注入 signed-by 指向本地 keyring，符合新版 apt 安全校验规范
  curl -fsSL https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list \
    | sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' \
    | sudo tee /etc/apt/sources.list.d/nvidia-container-toolkit.list >/dev/null

  sudo apt-get update -y
  sudo apt-get install -y nvidia-container-toolkit
fi

sudo nvidia-ctk runtime configure --runtime=docker
sudo systemctl restart docker

# ------------------------------------------------------------------------------
# Step 6: 输出版本汇总，便于一眼确认前置环境全部就绪
# ------------------------------------------------------------------------------
log "6. 安装结果汇总"
echo "make       : $(make --version | head -n 1)"
echo "go         : $(go version)"
echo "uv         : $(uv --version)"
echo "docker     : $(docker --version)"
echo "nvidia-ctk : $(nvidia-ctk --version | head -n 1)"
echo ""
echo "下一步（请先让 PATH 与 docker 组生效，例如新开终端或执行: source ~/.bashrc && newgrp docker）："
echo "  1) bash scripts/10-install-k3s.sh"
echo "  2) bash scripts/11-gpu-runtime.sh"
echo "  3) bash scripts/12-verify-gpu.sh"

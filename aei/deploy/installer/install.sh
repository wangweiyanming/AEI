#!/bin/sh
# AEI Framework 一键安装（Linux / macOS）
#
# 做四件事：铺文件 → `aei init`（建库、建管理员、写服务定义）→ 装载服务
# → 等健康检查通过。**最后一步不通过就不报成功**：装了一半的机器最怕
# 「脚本说装好了」，因为接下来所有人都会从错误的前提开始排障。
set -eu

SELF_DIR=$(cd "$(dirname "$0")" && pwd)
OS=$(uname -s)

PREFIX=""
PORT="8080"
DATA_DIR=""
PROFILE="single"
LOCALE=""
OFFLINE="0"
WITH_SERVICE="1"
WITH_START="1"

usage() {
	cat <<'USAGE'
用法：sudo ./install.sh [选项]

  --prefix <dir>    安装目录（Linux 默认 /opt/aei，macOS 默认 /usr/local/aei）
  --data-dir <dir>  数据目录（默认 <prefix>/var/lib/aei）
  --port <n>        服务端口（默认 8080）
  --profile <p>     部署形态 single|standard|scale（默认 single）
  --locale <l>      界面语言，如 zh-Hans
  --offline         离线模式（不尝试下载任何资产）
  --noninteractive  无人值守（本脚本恒为无人值守，接受该参数以兼容文档写法）
  --no-service      只装文件并初始化，不写入系统服务定义
  --no-start        写好服务定义但不立即启动
  -h, --help        显示本帮助
USAGE
}

while [ $# -gt 0 ]; do
	case "$1" in
	--prefix) PREFIX=${2:?--prefix 需要参数}; shift 2 ;;
	--data-dir) DATA_DIR=${2:?--data-dir 需要参数}; shift 2 ;;
	--port) PORT=${2:?--port 需要参数}; shift 2 ;;
	--profile | --mode) PROFILE=${2:?--profile 需要参数}; shift 2 ;;
	--locale) LOCALE=${2:?--locale 需要参数}; shift 2 ;;
	--offline) OFFLINE="1"; shift ;;
	--noninteractive) shift ;;
	--no-service) WITH_SERVICE="0"; shift ;;
	--no-start) WITH_START="0"; shift ;;
	-h | --help) usage; exit 0 ;;
	*) echo "未知参数：$1" >&2; usage >&2; exit 2 ;;
	esac
done

if [ -z "$PREFIX" ]; then
	if [ "$OS" = "Darwin" ]; then PREFIX="/usr/local/aei"; else PREFIX="/opt/aei"; fi
fi
if [ -z "$DATA_DIR" ]; then DATA_DIR="$PREFIX/var/lib/aei"; fi

SRC_BIN="$SELF_DIR/bin/aei"
if [ ! -x "$SRC_BIN" ] && [ -f "$SELF_DIR/bin/aei" ]; then chmod +x "$SELF_DIR/bin/aei"; fi
if [ ! -f "$SRC_BIN" ]; then
	echo "安装包不完整：找不到 bin/aei（当前目录 $SELF_DIR）" >&2
	exit 1
fi
# 迁移脚本必须跟着走。不带它的后果不是「装不上」，而是「装上一个空库还报成功」——
# 所以这里当硬前置检查，而不是让 aei init 到后面才发现。
# **两个方言都查**：安装包按平台出，但同一个包既可能跑
# SQLite 也可能配 AEI_PG_DSN 切 PostgreSQL；只带 sqlite 那一份，装完切
# PG 的机器在 aei init / upgrade 那一步才炸——错误指向包缺文件，而排障的
# 人手里包是完整的（他不知道完整缺了哪一半）
for d in sqlite postgres; do
	if [ ! -d "$SELF_DIR/migrations/$d" ]; then
		echo "安装包不完整：找不到 migrations/$d（当前目录 $SELF_DIR）" >&2
		exit 1
	fi
done
# 投放清单跟包走：seed/ 里是标准规则集与工具的清单，
# 装好后 `aei seed --dir` 要读它。缺了它，想投规则集得回安装包里翻——
# 而安装包在现场通常早就删了。
if [ ! -d "$SELF_DIR/seed" ]; then
	echo "安装包不完整：找不到 seed（当前目录 $SELF_DIR）" >&2
	exit 1
fi

echo "==> 铺文件：$PREFIX"
mkdir -p "$PREFIX/bin" "$PREFIX/migrations"
cp -f "$SELF_DIR/bin/aei" "$PREFIX/bin/aei"
chmod 0755 "$PREFIX/bin/aei"
# 铺两个方言的迁移脚本：postgres 那份只有几十 KB，
# 「省掉它」省出的是「装完切 PG 必失败」。逐文件覆盖、**不先删目录**：
# 重装是常规用法，而 `rm -rf` 在目录被占用时会失败，于是重装变成
# 「必须先手动删目录」。
for d in sqlite postgres; do
	mkdir -p "$PREFIX/migrations/$d"
	for f in "$SELF_DIR"/migrations/$d/*.sql; do
		cp -f "$f" "$PREFIX/migrations/$d/"
	done
done
# 投放清单同样铺到安装目录，供 `aei seed --dir` 读取。
mkdir -p "$PREFIX/seed"
for f in "$SELF_DIR"/seed/*.json; do
	cp -f "$f" "$PREFIX/seed/"
done

# 命令入口：能写 /usr/local/bin 就软链过去，否则退到用户目录并如实说明。
LINK_DIR="/usr/local/bin"
if [ ! -w "$LINK_DIR" ]; then
	LINK_DIR="$HOME/.local/bin"
	mkdir -p "$LINK_DIR"
fi
ln -sf "$PREFIX/bin/aei" "$LINK_DIR/aei"
echo "    命令入口：$LINK_DIR/aei"
case ":$PATH:" in
*":$LINK_DIR:"*) ;;
*) echo "    提示：$LINK_DIR 不在 PATH 里，请把它加进去" ;;
esac

echo "==> 初始化：$DATA_DIR（端口 $PORT，形态 $PROFILE）"
# 用 "$@" 传参而不是拼字符串：数据目录带空格时，拼出来的命令会被拆成两段
set -- init --noninteractive --data-dir "$DATA_DIR" --port "$PORT" --mode "$PROFILE"
if [ -n "$LOCALE" ]; then set -- "$@" --locale "$LOCALE"; fi
if [ "$OFFLINE" = "1" ]; then set -- "$@" --offline; fi
if "$PREFIX/bin/aei" "$@"; then
	echo "    初始化完成"
elif [ -f "$DATA_DIR/config/aei.yaml" ]; then
	# 已装过的机器重跑安装脚本是正常操作（修别的问题时最常见），
	# 此时不重置任何口令，只继续往下装载服务。
	echo "    检测到已安装（$DATA_DIR/config/aei.yaml 存在），跳过初始化"
else
	echo "初始化失败，已停止。安装目录保留在 $PREFIX 供排查。" >&2
	exit 1
fi

SERVICE_FILE=""
if [ "$WITH_SERVICE" = "1" ]; then
	if [ "$OS" = "Darwin" ]; then
		SERVICE_FILE="$DATA_DIR/config/aei.plist"
		AGENTS="$HOME/Library/LaunchAgents"
		mkdir -p "$AGENTS"
		cp -f "$SERVICE_FILE" "$AGENTS/lab.aei.framework.plist"
		echo "==> 服务定义：$AGENTS/lab.aei.framework.plist"
		if [ "$WITH_START" = "1" ]; then
			launchctl unload "$AGENTS/lab.aei.framework.plist" 2>/dev/null || true
			launchctl load "$AGENTS/lab.aei.framework.plist"
		fi
	else
		SERVICE_FILE="$DATA_DIR/config/aei.service"
		if [ "$(id -u)" = "0" ]; then
			UNIT="/etc/systemd/system/aei.service"
		else
			UNIT="$HOME/.config/systemd/user/aei.service"
			mkdir -p "$(dirname "$UNIT")"
		fi
		cp -f "$SERVICE_FILE" "$UNIT"
		echo "==> 服务定义：$UNIT"
		if [ "$WITH_START" = "1" ]; then
			if [ "$(id -u)" = "0" ]; then
				systemctl daemon-reload
				systemctl enable --now aei
			else
				systemctl --user daemon-reload
				systemctl --user enable --now aei
			fi
		fi
	fi
fi

if [ "$WITH_START" != "1" ]; then
	echo "==> 已按 --no-start 部署，未启动。手动启动：$PREFIX/bin/aei serve --data-dir \"$DATA_DIR\""
	exit 0
fi

echo "==> 健康检查：http://127.0.0.1:$PORT/api/health"
i=0
while [ "$i" -lt 20 ]; do
	if command -v curl >/dev/null 2>&1; then
		code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/api/health" || true)
	elif command -v wget >/dev/null 2>&1; then
		code=$(wget -q -O /dev/null --server-response "http://127.0.0.1:$PORT/api/health" 2>&1 | awk '/HTTP\//{print $2}' | tail -1)
	else
		code=""
	fi
	if [ "$code" = "200" ]; then
		echo
		echo "部署完成。"
		echo "  安装目录：$PREFIX"
		echo "  数据目录：$DATA_DIR"
		echo "  健康检查：http://127.0.0.1:$PORT/api/health"
		echo "  自检：    $PREFIX/bin/aei doctor --data-dir \"$DATA_DIR\""
		exit 0
	fi
	i=$((i + 1))
	sleep 2
done

echo "服务已装载但健康检查未通过（最后状态：${code:-无响应}）。" >&2
echo "排查：$PREFIX/bin/aei doctor --data-dir \"$DATA_DIR\"" >&2
echo "日志：$DATA_DIR/logs" >&2
exit 1

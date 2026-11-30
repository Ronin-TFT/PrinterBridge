#!/bin/sh
# PrinterBridge Linux 安装脚本（systemd；麒麟、统信 UOS、Debian、Ubuntu、CentOS 等）
#
#   sudo sh scripts/install-linux.sh server [-hosts 192.168.1.10,printers.lan]
#       安装或升级网页服务：/usr/local/bin/printerbridge，配置 /etc/printerbridge，数据 /var/lib/printerbridge
#   sudo sh scripts/install-linux.sh agent [-server https://192.168.1.10:8787 -fingerprint sha256:…]
#       安装或升级主机客户端（连接 USB 打印机的电脑）；带上 -server 时立即注册（提示时粘贴注册码）
#   sudo sh scripts/install-linux.sh uninstall server|agent
#       停止并删除系统服务（保留配置和数据）
#
# 可以重复运行：已有的配置、证书、数据和注册信息不会被覆盖；升级时自动重启服务。
# 升级网页服务时：先用新程序检查配置；再停止服务、备份并检查数据库（<数据目录>/backups/pre-upgrade-<时间>，
# 只保留最近 5 份），旧程序一起放进这个备份目录；之后才替换程序。重启后确认服务就绪、版本正确，失败时显示回退步骤。
set -eu

BIN=/usr/local/bin/printerbridge
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/.." && pwd)

die() { echo "错误：$*" >&2; exit 1; }
say() { echo "==> $*"; }

[ "$(id -u)" = 0 ] || die "请用 sudo 运行"
command -v systemctl >/dev/null 2>&1 || die "没有找到 systemctl（本脚本只支持 systemd）"

find_binary() {
	for f in "$root/printerbridge" "$here/printerbridge" ./printerbridge; do
		if [ -f "$f" ]; then echo "$f"; return; fi
	done
	die "没有找到 printerbridge 程序，请在解压后的目录里运行本脚本"
}

nologin() {
	for s in /usr/sbin/nologin /sbin/nologin /bin/false; do
		if [ -x "$s" ]; then echo "$s"; return; fi
	done
	echo /bin/false
}

ensure_user() {
	if ! id "$1" >/dev/null 2>&1; then
		say "创建系统用户 $1"
		useradd --system --no-create-home --home-dir /nonexistent --shell "$(nologin)" "$1"
	fi
}

install_binary() {
	src=$(find_binary)
	"$src" version >/dev/null 2>&1 || die "$src 无法在这台电脑上运行（下载的安装包和 CPU 类型不匹配？运行 uname -m 查看）"
	say "安装程序 $BIN（$("$src" version)）"
	install -m 755 "$src" "$BIN.new"
	mv -f "$BIN.new" "$BIN"
}

install_unit() {
	unit=$1
	[ -f "$root/deploy/$unit" ] || die "没有找到 deploy/$unit"
	install -m 644 "$root/deploy/$unit" "/etc/systemd/system/$unit" || return 1
	systemctl daemon-reload || return 1
}

# 启动或重启服务；服务没有正常运行时返回 1（由调用者处理，不直接退出）
start_unit() {
	unit=$1
	if systemctl is-active --quiet "$unit"; then
		say "重启服务 $unit"
		systemctl restart "$unit" || return 1
	else
		say "启动服务 $unit"
		systemctl enable --now "$unit" || return 1
	fi
	systemctl enable "$unit" >/dev/null 2>&1 || true
	sleep 2
	systemctl is-active --quiet "$unit"
}

restart_or_start() {
	if ! start_unit "$1"; then
		journalctl -u "$1" -n 30 --no-pager || true
		die "服务没有正常运行，请查看上面的日志"
	fi
}

server() {
	hosts=""
	while [ $# -gt 0 ]; do
		case "$1" in
		-hosts) [ $# -ge 2 ] || die "-hosts 需要一个值"; hosts=$2; shift 2 ;;
		*) die "未知选项：$1" ;;
		esac
	done
	ensure_user printerbridge
	src=$(find_binary)
	"$src" version >/dev/null 2>&1 || die "$src 无法在这台电脑上运行（下载的安装包和 CPU 类型不匹配？运行 uname -m 查看）"
	# 新程序先放在 $BIN.new：检查、备份都通过之后才替换 $BIN，任何一步失败时正在使用的程序都不变
	[ -f "$root/deploy/printerbridge.service" ] || die "没有找到 deploy/printerbridge.service"
	new="$BIN.new"
	committed=0 # 1：程序已替换（之后的失败按回退步骤处理）
	was_active=0
	# 替换程序之前的任何失败：删除暂存的新程序；如果是本脚本停止的服务，重新启动旧版本
	upgrade_cleanup() {
		rm -f "$new"
		if [ "$committed" = 0 ] && [ "$was_active" = 1 ]; then
			echo "==> 重新启动原来的服务" >&2
			systemctl start printerbridge.service || true
		fi
	}
	trap upgrade_cleanup EXIT
	trap 'exit 130' INT TERM HUP # 被中断时也执行上面的清理
	install -m 755 "$src" "$new"
	cfg=/etc/printerbridge/serve.yaml
	install -d -m 700 -o printerbridge -g printerbridge /etc/printerbridge /var/lib/printerbridge
	say "检查配置和证书（$("$new" version)）"
	if [ -n "$hosts" ]; then
		"$new" init -config "$cfg" -data-dir /var/lib/printerbridge -hosts "$hosts" || die "生成配置或证书失败，没有升级"
	else
		"$new" init -config "$cfg" -data-dir /var/lib/printerbridge || die "生成配置或证书失败，没有升级"
	fi
	chown -R printerbridge:printerbridge /etc/printerbridge /var/lib/printerbridge
	chmod 700 /etc/printerbridge /var/lib/printerbridge
	say "用服务账号检查配置、证书和数据目录权限"
	runuser -u printerbridge -- "$new" serve -config "$cfg" -check-config \
		|| die "检查未通过，服务没有重启（如果是升级，旧版本仍在运行）。按上面的提示修改后再运行本脚本"
	# 升级：停止服务后备份并检查数据库（位置按配置中的 data_dir；新版本启动时可能升级数据库，升级后旧版本无法使用）
	if systemctl is-active --quiet printerbridge.service; then
		was_active=1
		say "停止服务以备份数据库"
		systemctl stop printerbridge.service
	fi
	# 记录升级前的程序版本，回退时 backup restore 会提示换回这个版本
	old_ver=""
	if [ -x "$BIN" ]; then old_ver=$("$BIN" version 2>/dev/null | awk '{print $2}') || old_ver=""; fi
	if ! bdir=$("$new" backup -config "$cfg" -pre-upgrade -from-version "$old_ver"); then
		die "备份或检查失败，没有升级（原来的程序没有改动）。请查看上面的错误"
	fi
	if [ -n "$bdir" ] && [ -f "$BIN" ]; then
		# 旧程序和这次的备份放在一起：多次重试升级时，每次的回退程序都不会被覆盖
		install -m 700 "$BIN" "$bdir/printerbridge.prev"
	fi
	say "安装程序 $BIN（$("$new" version)）"
	mv -f "$new" "$BIN"
	committed=1
	trap - EXIT INT TERM HUP
	if ! install_unit printerbridge.service || ! start_unit printerbridge.service || ! { say "等待服务就绪"; "$BIN" ready -config "$cfg" -timeout 90s; }; then
		journalctl -u printerbridge.service -n 30 --no-pager || true
		if [ -n "$bdir" ]; then
			echo
			echo "升级后服务没有正常运行。回退到升级前的版本和数据："
			echo "  sudo systemctl stop printerbridge"
			echo "  sudo $BIN backup restore -config $cfg -yes $bdir"
			if [ -f "$bdir/printerbridge.prev" ]; then echo "  sudo install -m 755 $bdir/printerbridge.prev $BIN"; fi
			echo "  sudo systemctl start printerbridge"
		fi
		die "服务没有正常运行，请查看上面的日志"
	fi
	if systemctl is-active --quiet printerbridge-agent.service; then
		say "重启主机客户端（与网页服务共用程序）"
		systemctl restart printerbridge-agent.service || echo "注意：主机客户端没有重启成功，请查看 journalctl -u printerbridge-agent"
	fi
	echo
	say "安装完成。"
	if [ -n "$bdir" ]; then
		echo "升级前的备份（含旧程序 printerbridge.prev）：$bdir"
	fi
	if [ -f /var/lib/printerbridge/setup-token.txt ]; then
		echo "首次使用：用浏览器打开上面列出的 https 地址，创建管理员时需要“设置令牌”，查看方法："
		echo "  sudo cat /var/lib/printerbridge/setup-token.txt"
	fi
	if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
		echo "防火墙已开启，如需局域网访问：sudo firewall-cmd --permanent --add-port=8787/tcp && sudo firewall-cmd --reload"
	elif command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q "Status: active"; then
		echo "防火墙已开启，如需局域网访问：sudo ufw allow 8787/tcp"
	fi
	echo "查看日志：sudo journalctl -u printerbridge -f"
}

agent() {
	srv=""; fp=""
	while [ $# -gt 0 ]; do
		case "$1" in
		-server) [ $# -ge 2 ] || die "-server 需要一个值"; srv=$2; shift 2 ;;
		-fingerprint) [ $# -ge 2 ] || die "-fingerprint 需要一个值"; fp=$2; shift 2 ;;
		*) die "未知选项：$1" ;;
		esac
	done
	state=/var/lib/printerbridge-agent
	ensure_user printerbridge-agent
	if [ -f /etc/systemd/system/printerbridge.service ]; then
		# 这台电脑也装了网页服务：两个服务共用同一个程序。换程序必须走 server 的升级流程（先备份数据库），
		# 这里只在版本已经一致时继续，不替换程序
		src=$(find_binary)
		if [ "$("$src" version 2>/dev/null)" != "$("$BIN" version 2>/dev/null)" ]; then
			die "这台电脑也安装了网页服务，客户端和它共用 $BIN。请先运行 sudo sh $0 server 升级（会先备份数据库，并重启客户端），再运行本命令"
		fi
		say "网页服务已安装相同版本的程序，直接使用 $BIN"
	else
		install_binary
	fi
	install -d -m 700 -o printerbridge-agent -g printerbridge-agent "$state"
	install_unit printerbridge-agent.service
	if ! runuser -u printerbridge-agent -- "$BIN" agent status -state-dir "$state" >/dev/null 2>&1; then
		if [ -z "$srv" ]; then
			echo
			say "程序已安装，还需要注册。先在网页“客户端”页生成注册码，然后运行："
			echo "  sudo sh $0 agent -server https://服务器地址:8787 -fingerprint sha256:…"
			echo "（服务器地址和指纹在同一页面上能看到）"
			exit 0
		fi
		say "注册客户端（提示时粘贴注册码，然后按回车）"
		if [ -n "$fp" ]; then
			runuser -u printerbridge-agent -- "$BIN" agent enroll -state-dir "$state" -server "$srv" -server-fingerprint "$fp" </dev/tty
		else
			runuser -u printerbridge-agent -- "$BIN" agent enroll -state-dir "$state" -server "$srv" </dev/tty
		fi
	else
		say "已经注册过，保留原来的注册信息"
	fi
	restart_or_start printerbridge-agent.service
	echo
	say "安装完成。回到网页“打印机”页，批准这台电脑上报的打印队列。"
	echo "查看日志：sudo journalctl -u printerbridge-agent -f"
}

uninstall() {
	[ $# -eq 1 ] || die "用法：uninstall server|agent"
	case "$1" in
	server) unit=printerbridge.service ;;
	agent) unit=printerbridge-agent.service ;;
	*) die "用法：uninstall server|agent" ;;
	esac
	systemctl disable --now "$unit" 2>/dev/null || true
	rm -f "/etc/systemd/system/$unit"
	systemctl daemon-reload
	say "已删除服务 $unit。配置和数据保留在 /etc/printerbridge、/var/lib/printerbridge*，确实不需要时再手动删除。"
}

[ $# -ge 1 ] || die "用法：$0 server|agent|uninstall …（见脚本开头的说明）"
cmd=$1; shift
case "$cmd" in
server) server "$@" ;;
agent) agent "$@" ;;
uninstall) uninstall "$@" ;;
*) die "未知命令：$cmd（应为 server、agent 或 uninstall）" ;;
esac

#!/usr/bin/env bash
# lh-graceful-restart.sh — 让 LuckyAgent 在收完当前这一轮之后再重启自己。
#
# 用法:
#   lh-graceful-restart.sh [延迟秒数]
#   lh-graceful-restart.sh [--delay 20] [--timeout 60] [--no-rollback] [--dry-run]
#
# 做四件事:
#   1. 立刻返回：用 `systemd-run --user --on-active` 把重启 worker 放进独立的
#      transient unit，它不在 luckyagent-api.service 的 cgroup 里，所以服务停止
#      时不会把重启动作本身一起杀掉。
#   2. 延时宽限（默认 20 秒）：给当前这一轮留出生成并投递最终回复的时间。
#   3. 优雅停止：Worker 用 `systemctl --user restart` 发 SIGTERM，让 lh serve
#      走自己的 Stop()（HTTP Shutdown、gateway/插件清理），systemd 等进程退出
#      后再拉起新二进制；不会直接 SIGKILL。
#   4. 起后验活 + 失败回滚：轮询新 MainPID 与 /api/v1/health/live；若新版本在
#      超时内没起来，默认把 ~/.local/bin/lh 软链切回旧二进制再重启一次。
#
# 可用环境变量覆盖:
#   LUCKYAGENT_RESTART_SERVICE     默认 luckyagent-api.service
#   LUCKYAGENT_RESTART_HEALTH_URL  默认 http://127.0.0.1:9090/api/v1/health/live
#   LUCKYAGENT_RESTART_UNIT        默认 luckyagent-graceful-restart
#   LUCKYAGENT_RESTART_DELAY       默认 20（秒）
#   LUCKYAGENT_RESTART_TIMEOUT     默认 60（秒，验活等待）
#   LH_BIN                         默认 $HOME/.local/bin/lh（部署软链）
#   LUCKYAGENT_HOME                默认 $HOME/.luckyagent（日志/锁所在目录）

set -Eeuo pipefail

SERVICE="${LUCKYAGENT_RESTART_SERVICE:-luckyagent-api.service}"
HEALTH_URL="${LUCKYAGENT_RESTART_HEALTH_URL:-http://127.0.0.1:9090/api/v1/health/live}"
LUCKYAGENT_HOME="${LUCKYAGENT_HOME:-$HOME/.luckyagent}"
RUNTIME_DIR="$LUCKYAGENT_HOME/runtime"
LOG_FILE="$RUNTIME_DIR/lh-graceful-restart.log"
LOCK_FILE="$RUNTIME_DIR/lh-graceful-restart.lock"
LH_LINK="${LH_BIN:-$HOME/.local/bin/lh}"
UNIT="${LUCKYAGENT_RESTART_UNIT:-luckyagent-graceful-restart}"
DEFAULT_DELAY="${LUCKYAGENT_RESTART_DELAY:-20}"
DEFAULT_TIMEOUT="${LUCKYAGENT_RESTART_TIMEOUT:-60}"

log_event() {
    printf '%s [pid %s] %s\n' "$(date '+%Y-%m-%d %H:%M:%S%z')" "$$" "$*" >>"$LOG_FILE"
}

die() {
    echo "lh-graceful-restart: $*" >&2
    exit 1
}

usage() {
    cat <<'EOF'
用法: lh-graceful-restart.sh [选项] [延迟秒数]

  --delay SEC      安排后等待多少秒再真正重启（默认 20）
  --timeout SEC    重启后等待新实例健康的最长秒数（默认 60）
  --no-rollback    新版本起不来时不自动切回旧二进制
  --dry-run, -n    只打印计划，不安排重启
  --help, -h       显示本帮助

默认行为：立即返回并打印“已安排”，重启在后台宽限期结束后自动完成。
日志：~/.luckyagent/runtime/lh-graceful-restart.log
EOF
}

is_uint() {
    [[ "$1" =~ ^[0-9]+$ ]]
}

# ---------------------------------------------------------------------------
# Worker：由 systemd transient timer 在宽限期后拉起，工作在独立 cgroup 中。
# ---------------------------------------------------------------------------

wait_for_new_instance() {
    local old_pid="$1" wait_seconds="$2"
    local deadline=$(( $(date +%s) + wait_seconds ))
    local pid state
    NEW_PID=""
    NEW_STATE=""
    while :; do
        pid="$(systemctl --user show -p MainPID --value "$SERVICE" 2>/dev/null || true)"
        state="$(systemctl --user is-active "$SERVICE" 2>/dev/null || true)"
        NEW_PID="$pid"
        NEW_STATE="$state"
        if [[ "$pid" =~ ^[1-9][0-9]*$ && "$pid" != "$old_pid" && "$state" == "active" ]]; then
            if curl -fsS --max-time 2 "$HEALTH_URL" >/dev/null 2>&1; then
                return 0
            fi
        fi
        if (( $(date +%s) >= deadline )); then
            return 1
        fi
        sleep 1
    done
}

atomic_symlink() {
    local target="$1" link="$2" tmp
    tmp="${link}.rollback.$$"
    rm -f "$tmp"
    ln -s "$target" "$tmp"
    mv -Tf "$tmp" "$link"
}

worker_main() {
    mkdir -p "$(dirname "$LOG_FILE")"
    # 同一时间只允许一个重启 worker，避免连点造成连环重启。
    exec 9>"$LOCK_FILE"
    if ! flock -n 9; then
        log_event "worker skipped: another restart worker is holding $LOCK_FILE"
        return 0
    fi

    log_event "worker started service=$SERVICE health=$HEALTH_URL timeout=${TIMEOUT}s rollback=$ROLLBACK"

    local old_pid old_target rc=0
    old_pid="$(systemctl --user show -p MainPID --value "$SERVICE" 2>/dev/null || true)"
    if ! [[ "$old_pid" =~ ^[1-9][0-9]*$ ]]; then
        log_event "ERROR service $SERVICE is not running (MainPID=${old_pid:-empty}); nothing to restart"
        return 1
    fi
    # 回滚目标必须取“正在跑的旧进程”可执行文件，而不是 $LH_LINK 当前指向。
    # 部署新二进制时软链通常已经先切到新版本，此时 readlink $LH_LINK 拿到的是
    # 新版本，回滚到它就等于又拉起一次坏版本。版本化部署下旧进程的
    # /proc/<pid>/exe 仍指向旧版本文件。
    old_target="$(readlink -f "/proc/$old_pid/exe" 2>/dev/null || true)"

    log_event "old instance pid=$old_pid running_binary=${old_target:-unknown} target_binary=$(readlink -f "$LH_LINK" 2>/dev/null || echo unknown); sending SIGTERM via systemctl restart"
    # systemctl restart 会先 stop（SIGTERM，由 lh serve 自己优雅收尾）再 start。
    # 这里只给客户端一个远大于 TimeoutStopUSec(90s) 的兜底上限。
    timeout --kill-after=5s 105s systemctl --user restart "$SERVICE" >/dev/null 2>&1 || rc=$?
    log_event "systemctl restart returned rc=$rc"

    if wait_for_new_instance "$old_pid" "$TIMEOUT"; then
        log_event "SUCCESS service restarted old_pid=$old_pid new_pid=$NEW_PID binary=$(readlink -f "/proc/$NEW_PID/exe" 2>/dev/null || echo unknown) health=ok"
        return 0
    fi

    log_event "ERROR new instance not healthy within ${TIMEOUT}s (pid=${NEW_PID:-0} state=${NEW_STATE:-unknown})"
    if [[ "$ROLLBACK" != "1" ]]; then
        log_event "ERROR rollback disabled by --no-rollback"
        return 1
    fi
    if [[ -z "$old_target" || ! -x "$old_target" ]]; then
        log_event "ERROR rollback skipped: previous binary unavailable (${old_target:-empty})"
        return 1
    fi
    if [[ ! -L "$LH_LINK" ]]; then
        log_event "ERROR rollback skipped: $LH_LINK is not a symlink, refusing to overwrite it"
        return 1
    fi

    log_event "ROLLBACK switching $LH_LINK -> $old_target"
    if ! atomic_symlink "$old_target" "$LH_LINK"; then
        log_event "FATAL rollback symlink switch failed; manual intervention required"
        return 1
    fi
    systemctl --user reset-failed "$SERVICE" >/dev/null 2>&1 || true
    rc=0
    timeout --kill-after=5s 105s systemctl --user restart "$SERVICE" >/dev/null 2>&1 || rc=$?
    log_event "rollback systemctl restart returned rc=$rc"

    if wait_for_new_instance "$old_pid" "$TIMEOUT"; then
        log_event "ROLLBACK SUCCESS service healthy on previous binary pid=$NEW_PID (old_pid=$old_pid)"
        return 1
    fi
    log_event "FATAL rollback instance also unhealthy within ${TIMEOUT}s (pid=${NEW_PID:-0} state=${NEW_STATE:-unknown}); manual intervention required"
    return 1
}

# ---------------------------------------------------------------------------
# 入口参数解析
# ---------------------------------------------------------------------------

if [[ "${1:-}" == "--worker" ]]; then
    shift
    TIMEOUT="$DEFAULT_TIMEOUT"
    ROLLBACK="1"
    while (( $# )); do
        case "$1" in
            --service) SERVICE="${2:?--service needs a value}"; shift 2 ;;
            --health-url) HEALTH_URL="${2:?--health-url needs a value}"; shift 2 ;;
            --log-file) LOG_FILE="${2:?--log-file needs a value}"; shift 2 ;;
            --link) LH_LINK="${2:?--link needs a value}"; shift 2 ;;
            --timeout) TIMEOUT="${2:?--timeout needs a value}"; shift 2 ;;
            --no-rollback) ROLLBACK="0"; shift ;;
            *) die "worker: unknown argument: $1" ;;
        esac
    done
    worker_main
    exit $?
fi

DELAY="$DEFAULT_DELAY"
TIMEOUT="$DEFAULT_TIMEOUT"
ROLLBACK="1"
DRY_RUN="0"

while (( $# )); do
    case "$1" in
        --delay) [[ $# -ge 2 ]] || die "--delay 需要一个秒数"; DELAY="$2"; shift 2 ;;
        --delay=*) DELAY="${1#*=}"; shift ;;
        --timeout) [[ $# -ge 2 ]] || die "--timeout 需要一个秒数"; TIMEOUT="$2"; shift 2 ;;
        --timeout=*) TIMEOUT="${1#*=}"; shift ;;
        --no-rollback) ROLLBACK="0"; shift ;;
        --dry-run|-n) DRY_RUN="1"; shift ;;
        --help|-h) usage; exit 0 ;;
        -*) die "未知选项: $1（--help 查看用法）" ;;
        *)
            is_uint "$1" || die "无法识别的参数: $1（延迟请用整数秒）"
            DELAY="$1"; shift ;;
    esac
done

is_uint "$DELAY" || die "--delay 必须是非负整数秒，收到: $DELAY"
is_uint "$TIMEOUT" || die "--timeout 必须是非负整数秒，收到: $TIMEOUT"
(( TIMEOUT >= 1 )) || die "--timeout 至少为 1 秒"
(( DELAY <= 600 )) || die "--delay 上限 600 秒"
(( TIMEOUT <= 600 )) || die "--timeout 上限 600 秒"

for bin in systemctl systemd-run flock curl; do
    command -v "$bin" >/dev/null 2>&1 || die "缺少命令: $bin"
done
systemctl --user show -p LoadState --value "$SERVICE" >/dev/null 2>&1 \
    || die "无法连接 user systemd 或读取单元 $SERVICE"
[[ "$(systemctl --user show -p LoadState --value "$SERVICE")" == "loaded" ]] \
    || die "systemd user 单元 $SERVICE 不存在"

OLD_PID="$(systemctl --user show -p MainPID --value "$SERVICE" 2>/dev/null || true)"
[[ "$OLD_PID" =~ ^[1-9][0-9]*$ ]] \
    || die "$SERVICE 当前没有在运行（MainPID=${OLD_PID:-空}）；本脚本只用于运行中实例的自我重启"
OLD_STATE="$(systemctl --user show -p ActiveState --value "$SERVICE" 2>/dev/null || true)"
OLD_TARGET="$(readlink -f "$LH_LINK" 2>/dev/null || true)"
RUNNING_BIN="$(readlink -f "/proc/$OLD_PID/exe" 2>/dev/null || true)"

if [[ "$DRY_RUN" == "1" ]]; then
    echo "【dry-run】不会安排任何重启。"
    echo "  目标服务：$SERVICE（$OLD_STATE，PID $OLD_PID）"
    echo "  当前运行二进制：${RUNNING_BIN:-未知}"
    echo "  下次启动二进制：${OLD_TARGET:-$LH_LINK（无法解析）}"
    echo "  宽限延迟：${DELAY}s   验活超时：${TIMEOUT}s   失败回滚：$([[ "$ROLLBACK" == "1" ]] && echo 开 || echo 关)"
    echo "  验活地址：$HEALTH_URL"
    echo "  日志文件：$LOG_FILE"
    echo "  执行方式：systemd-run --user --unit=$UNIT --on-active=${DELAY}s …"
    exit 0
fi

mkdir -p "$RUNTIME_DIR"
touch "$LOG_FILE" "$LOCK_FILE" 2>/dev/null || true

# 已有待执行的 timer 或正在重启的 worker：不重复排队。
if systemctl --user is-active --quiet "$UNIT.timer" 2>/dev/null \
    || systemctl --user is-active --quiet "$UNIT.service" 2>/dev/null; then
    echo "已有一次优雅重启在排队或进行中（$UNIT）。"
    echo "日志：$LOG_FILE"
    exit 0
fi
# 清掉此前失败留下的同名 transient unit，避免 systemd-run 报 unit exists。
systemctl --user reset-failed "$UNIT.timer" "$UNIT.service" >/dev/null 2>&1 || true

SELF="$(readlink -f "${BASH_SOURCE[0]}")"
[[ -r "$SELF" ]] || die "无法定位脚本自身路径"

CMD=(systemd-run --user --quiet --collect
    --unit="$UNIT"
    --description="LuckyAgent graceful self-restart"
    --on-active="${DELAY}s"
    --timer-property=AccuracySec=100ms
    -- "$SELF" --worker
    --service "$SERVICE"
    --health-url "$HEALTH_URL"
    --log-file "$LOG_FILE"
    --link "$LH_LINK"
    --timeout "$TIMEOUT")
if [[ "$ROLLBACK" != "1" ]]; then
    CMD+=(--no-rollback)
fi

if ! "${CMD[@]}"; then
    die "systemd-run 安排定时重启失败（详见上方报错）"
fi

log_event "scheduled unit=$UNIT service=$SERVICE old_pid=$OLD_PID running_binary=${RUNNING_BIN:-unknown} target_binary=${OLD_TARGET:-unknown} delay=${DELAY}s timeout=${TIMEOUT}s rollback=$ROLLBACK"
echo "已安排优雅重启：${DELAY} 秒后重启 $SERVICE（当前 PID $OLD_PID）。"
echo "宽限期内会正常收完本轮回复；重启在独立 systemd unit 中执行，不会截断当前工具调用。"
echo "查看进度：tail -f $LOG_FILE"

#!/usr/bin/env bash

readonly APP_ROOT="/dev/shm/kvmcomm"
readonly SCRIPTS_ROOT="${APP_ROOT}/scripts"
readonly LOG_DIR="/var/log/kvmcomm"
readonly LOG_FILE="${LOG_DIR}/kvmcommd.log"
readonly SERVER_SEL_FILE_BOOT="/boot/.server.txt"
readonly SERVER_SEL_FILE="/etc/kvm/server.txt"
readonly SERVER_DEF="nanokvm"
readonly TARGETS=(
    "${APP_ROOT}/ui/kvm_ui"
    "${APP_ROOT}/vin/kvm_vin"
)
readonly REQUIRED_FIRMWARE_VERSION="v1.0.15"
readonly LVSRCS="/kvmcomm/ui/srcs"
readonly LVDST="/kvmcomm/ui/dst"
readonly LVFRAME_FORGE="/kvmcomm/ui/frameforge"
readonly LVSRCS_GEN_CMD="${LVFRAME_FORGE} --auto2 ${LVSRCS} ${LVDST}"

# Logs live on a size-capped tmpfs (var-log-kvmcomm.mount). Cut any *.log that
# has grown past LOG_MAX_KB back to its last LOG_KEEP_KB, kept as *.log.1, so
# the newest output is never the part that is lost. O_APPEND writers (the
# shell redirections) carry on at the new end; du counts allocated blocks, so a
# writer that does not append (sparse after the cut) is not trimmed in a loop.
readonly LOG_MAX_KB=2048
readonly LOG_KEEP_KB=256
trim_logs() {
    local f kb
    for f in "$LOG_DIR"/*.log; do
        [ -f "$f" ] || continue
        kb=$(du -k "$f" 2>/dev/null | cut -f1)
        if [ "${kb:-0}" -gt "$LOG_MAX_KB" ]; then
            tail -c "${LOG_KEEP_KB}K" "$f" >"$f.1" 2>/dev/null || true
            : >"$f"
        fi
    done
}

declare -A CHILD_PIDS=()
declare -A FAIL_COUNTS=()
declare -A WAS_RESTARTED=()

graceful_stop() {
    echo "$(date) - Received stop signal, terminating child processes..." >>"$LOG_FILE"
    # Terminate all daemons
    for pid in "${CHILD_PIDS[@]}"; do
        kill -SIGTERM "$pid" 2>/dev/null && wait "$pid" 2>/dev/null
    done
    # Stop hardware devices
    "${SCRIPTS_ROOT}/gpio.sh" stop >>"$LOG_FILE" 2>&1
    echo "Service has stopped" >>"$LOG_FILE"
    exit 0
}

start_nanokvm() {
    echo "$(date) - Starting server -- nanokvm" >>"$LOG_FILE"
    systemctl start nanokvm
}

start_pikvm() {
    echo "$(date) - Starting server -- pikvm" >>"$LOG_FILE"
    systemd-tmpfiles --create /usr/lib/tmpfiles.d/kvmd.conf

    if [ ! -d "/run/kvmd" ] && [ -f "/etc/kvmd/scripts/pikvm_init.sh" ]; then
        /etc/kvmd/scripts/pikvm_init.sh
        sleep 1
        systemd-tmpfiles --create /usr/lib/tmpfiles.d/kvmd.conf
    fi

    systemctl start kvmd-nginx.service
    systemctl start kvmd.service kvmd-ipmi.service kvmd-janus.service kvmd-media.service kvmd-otg.service kvmd-vnc.service kvmd-webterm.service
}

stop_service_and_wait() {
    local svc_name=$1
    systemctl stop "$svc_name"

    echo "$(date) - Waiting for $svc_name to fully stop..." >>"$LOG_FILE"
    for i in {1..10}; do
        if ! systemctl is-active --quiet "$svc_name"; then
            echo "$(date) - $svc_name stopped." >>"$LOG_FILE"
            return
        fi
        sleep 1
    done
    echo "$(date) - Warning: $svc_name still running after 10s" >>"$LOG_FILE"
}

# LCD preview shim (support/native/preview_on_demand): the capture-to-scaler
# link for the LCD preview exists only while kvm_ui pulls preview frames.
# kvm_vin and kvm_ui must both run with it or both without, so both launches
# check the same file. Prints the env prefix for a launch in role $1.
readonly PREVIEW_SHIM="${APP_ROOT}/lib/libpreview_on_demand.so"
preview_shim_env() {
    [ -f "$PREVIEW_SHIM" ] && echo "env KVM_PREVIEW_ROLE=$1 LD_PRELOAD=$PREVIEW_SHIM"
}

start_kvm_vin() {
    echo "$(date) - Starting server -- kvm_vin" >>"$LOG_FILE"

    # stop kvm_ui if running
    pkill -x kvm_ui >/dev/null 2>&1 || true

    if systemctl is-active --quiet nanokvm.service; then
        echo "$(date) - nanokvm.service is active, restarting..." >>"$LOG_FILE"
        stop_service_and_wait nanokvm.service
        $(preview_shim_env vin) "${APP_ROOT}/vin/kvm_vin" &
        sleep 0.5
        systemctl start nanokvm.service
    elif systemctl is-active --quiet kvmd.service; then
        echo "$(date) - kvmd.service is active, restarting..." >>"$LOG_FILE"
        stop_service_and_wait kvmd.service
        $(preview_shim_env vin) "${APP_ROOT}/vin/kvm_vin" &
        sleep 0.5
        systemctl start kvmd.service
    else
        $(preview_shim_env vin) "${APP_ROOT}/vin/kvm_vin" &
    fi
}

. "${SCRIPTS_ROOT}/ko_override.sh" 2>/dev/null || ko_override_ok() { [ -f "$1" ]; }

# Path to load for a module shipped at $1: Slot B override first when booted on
# Slot B, else /kvmcomm/ko_<kver>/ override unless older (see ko_override.sh).
pick_ko() {
    local shipped="$1" kver override selected
    kver=$(uname -r)
    override="/kvmcomm/ko_${kver}/${shipped##*/}"
    if declare -F ko_select_module >/dev/null 2>&1; then
        selected=$(ko_select_module "$shipped" "$kver" "${BOOT_SLOT:-}")
        if [ "$selected" = "$shipped" ] && [ -f "$override" ] && [ "$override" != "$shipped" ]; then
            echo "$(date) - Ignoring $override: older than $shipped" >>"$LOG_FILE"
        fi
        echo "$selected"
        return
    fi
    if ko_override_ok "$override" "$shipped"; then
        echo "$override"
        return
    fi
    if [ -f "$override" ]; then
        echo "$(date) - Ignoring $override: older than $shipped" >>"$LOG_FILE"
    fi
    echo "$shipped"
}

unload_ko() {
    local ko_input="$1"
    local ko_name

    if [ -z "$ko_input" ]; then
        echo "$(date) - Error: No module name provided." >>"$LOG_FILE"
        return 1
    fi

    ko_name=$(basename "$ko_input" .ko)

    if lsmod | grep -q "^$ko_name"; then
        echo "$(date) - Module '$ko_name' is loaded, unloading..." >>"$LOG_FILE"
        if rmmod "$ko_name"; then
            echo "$(date) - Module '$ko_name' unloaded successfully." >>"$LOG_FILE"
            return 0
        else
            echo "$(date) - Error: Failed to unload module '$ko_name'." >>"$LOG_FILE"
            return 1
        fi
    else
        echo "$(date) - Module '$ko_name' not loaded, skipping unload." >>"$LOG_FILE"
        return 0
    fi
}

load_ko() {
    local ko_input="$1"
    local ko_path
    ko_path=$(pick_ko "$ko_input")

    if [ ! -f "$ko_path" ]; then
        echo "$(date) - Error: Kernel module file '$ko_path' not found." >>"$LOG_FILE"
        return 1
    fi

    local ko_name
    ko_name=$(basename "$ko_path" .ko)

    if lsmod | grep -q "^$ko_name"; then
        echo "$(date) - Module '$ko_name' already loaded." >>"$LOG_FILE"
        return 0
    fi

    if insmod "$ko_path"; then
        echo "$(date) - Module '$ko_name' loaded successfully." >>"$LOG_FILE"
        return 0
    else
        echo "$(date) - Error: Failed to load module '$ko_name'." >>"$LOG_FILE"
        return 1
    fi
}

version_lt() {
    [ "$1" = "$2" ] && return 1
    local IFS=.
    local i ver1=($1) ver2=($2)
    for ((i = ${#ver1[@]}; i < ${#ver2[@]}; i++)); do
        ver1[i]=0
    done
    for ((i = 0; i < ${#ver2[@]}; i++)); do
        if ((10#${ver1[i]} < 10#${ver2[i]})); then
            return 0
        elif ((10#${ver1[i]} > 10#${ver2[i]})); then
            return 1
        fi
    done
    return 1
}

check_firmware_update() {
    local current_version="unknown"

    if [ -f /boot/ver ]; then
        current_version=$(</boot/ver)

        if echo "$current_version" | grep -qi 'custom'; then
            current_version="custom"
        fi
    fi
    echo "$(date) - Current firmware version: $current_version" >>"$LOG_FILE"

    if [ "$current_version" = "custom" ]; then
        echo "$(date) - Custom firmware detected, skipping update check." >>"$LOG_FILE"
        return
    fi

    if [[ "$current_version" =~ v[0-9]+\.[0-9]+\.[0-9]+ ]]; then
        current_version="${BASH_REMATCH[0]}"
        cur="${current_version#v}"
        req="${REQUIRED_FIRMWARE_VERSION#v}"
    else
        echo "$(date) - Firmware version is invalid or missing ('$current_version'), forcing update." >>"$LOG_FILE"
        cur="0.0.0"
        req="${REQUIRED_FIRMWARE_VERSION#v}"
    fi

    if version_lt "$cur" "$req"; then
        echo "$(date) - Updating firmware to version $REQUIRED_FIRMWARE_VERSION" >>"$LOG_FILE"

        local cache_dir="/root/.kvmcache"
        local req_ver="${REQUIRED_FIRMWARE_VERSION#v}"
        local firmware_file="$cache_dir/axera_firmware_v${req_ver}.tar.xz"

        if [ -f "$firmware_file" ]; then
            echo "$(date) - Found cached firmware package: $firmware_file" >>"$LOG_FILE"
            "$SCRIPTS_ROOT/firmware_update.sh" update "$firmware_file" >>"$LOG_FILE" 2>&1
        else
            echo "$(date) - No cached firmware found, updating by download $REQUIRED_FIRMWARE_VERSION" >>"$LOG_FILE"
            "$SCRIPTS_ROOT/firmware_update.sh" update "$REQUIRED_FIRMWARE_VERSION" >>"$LOG_FILE" 2>&1
        fi
    else
        echo "$(date) - Firmware is up-to-date." >>"$LOG_FILE"
    fi

    if [ -f "/var/run/reboot-required" ]; then
        echo "$(date) - Firmware update reboot required." >>"$LOG_FILE"
        sync
        echo "Rebooting in 3 seconds..." >>"$LOG_FILE"
        sleep 3
        systemctl reboot
    fi
}

#==================== main ====================#
mkdir -p "$LOG_DIR"
echo "$(date) - Starting kvmcomm service (PID:$$)" >>"$LOG_FILE"

# 32-bit SoC register access: soc_reg ADDR (read, prints hex) / soc_reg ADDR VALUE (write).
# The Jammy rootfs ships no `devmem`, so fall back to busybox's applet, then to
# python3 on /dev/mem (kernel has CONFIG_DEVMEM=y, STRICT_DEVMEM off).
soc_reg() {
    if command -v devmem >/dev/null 2>&1; then
        devmem "$1" 32 ${2:+"$2"}
    elif command -v busybox >/dev/null 2>&1 && busybox --list 2>/dev/null | grep -qx devmem; then
        busybox devmem "$1" 32 ${2:+"$2"}
    elif command -v python3 >/dev/null 2>&1; then
        python3 -I - "$1" ${2:+"$2"} <<'PY'
import mmap, os, sys
addr = int(sys.argv[1], 0)
page, off = addr & ~0xFFF, addr & 0xFFF
write = len(sys.argv) > 2
fd = os.open("/dev/mem", (os.O_RDWR if write else os.O_RDONLY) | os.O_SYNC)
m = mmap.mmap(fd, 4096, mmap.MAP_SHARED,
              mmap.PROT_READ | (mmap.PROT_WRITE if write else 0), offset=page)
words = memoryview(m).cast("I")  # single aligned 32-bit loads/stores
if write:
    words[off // 4] = int(sys.argv[2], 0) & 0xFFFFFFFF
else:
    print("0x%08X" % words[off // 4])
PY
    else
        return 127
    fi
}

# fw_printenv/fw_setenv from /opt/swupdate need its bundled libubootenv, which
# is not on the Jammy loader path.
uboot_env() {
    if [ -d /opt/swupdate/lib ]; then
        LD_LIBRARY_PATH="/opt/swupdate/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}" "$@"
    else
        "$@"
    fi
}

# Mark the slot that actually booted as good (same as vendor S99checkboot start).
# BL1 (bl1/core/boot/boot.c select_slot_ab) consumes the booted slot's BOOTABLE
# bit on every warm boot; without re-arming it, the next warm reset falls back
# to the other slot. The slot comes from the hardware register, not from the
# U-Boot env, which can be stale after a BL1 fallback. Never touch the other
# slot's bits.
# TOP_CHIPMODE_GLB_BACKUP0: 0x2390024 readback, 0x2390028 set, 0x239002C clear.
#   BIT2 SLOTA, BIT3 SLOTB, BIT4 SLOTA_BOOTABLE, BIT5 SLOTB_BOOTABLE, BIT7 BOOT_KERNEL_FAIL
# ON-DEVICE CHECK: `soc_reg 0x2390024` showed 0x4 after booting slot A
# (verified 2026-11-14). PENDING: confirm 0x8 (not 0x4) after booting slot B.
# Read the active boot slot ('A', 'B', or empty) from TOP_CHIPMODE_GLB_BACKUP0
# without altering bootable flags or U-Boot env.
read_boot_slot() {
    local raw reg
    raw=$(soc_reg 0x2390024 2>/dev/null) || raw=""
    raw=$(printf '%s\n' "$raw" | grep -oiE '0x[0-9a-f]+' | tail -n1 || true)
    [ -n "$raw" ] || return 0
    reg=$((raw))
    case $((reg & 0xC)) in
        4) echo A ;;
        8) echo B ;;
    esac
}

mark_booted_slot_good() {
    local slot token env_slot
    slot=$(read_boot_slot)
    case "$slot" in
        A) token=0x10 ;;
        B) token=0x20 ;;
        *)
            echo "$(date) - Boot slot: cannot determine active slot from 0x2390024; not arming" >>"$LOG_FILE"
            return 0
            ;;
    esac

    soc_reg 0x239002C 0x80 2>/dev/null || true # clear BOOT_KERNEL_FAIL
    soc_reg 0x2390028 "$token" 2>/dev/null || true # re-arm only the booted slot
    echo "$(date) - Boot slot ${slot} marked bootable" >>"$LOG_FILE"

    env_slot=$(uboot_env fw_printenv bootsystem 2>/dev/null | sed -n 's/^bootsystem=//p' | tail -n1 || true)
    if [ "$env_slot" != "$slot" ]; then
        echo "$(date) - Boot slot: bootsystem env '${env_slot}' disagrees with hardware; setting ${slot}" >>"$LOG_FILE"
        uboot_env fw_setenv bootsystem "$slot" 2>/dev/null || true
    fi
}
BOOT_SLOT=$(read_boot_slot)
echo "$(date) - Booted hardware slot: ${BOOT_SLOT:-unknown}" >>"$LOG_FILE"

# One-time repairs of device state (see device_repairs.sh). kvmcomm's postinst
# runs the same script, but a firmware-package update never runs postinst, so
# apply them here too. A no-op once applied.
"${SCRIPTS_ROOT}/device_repairs.sh" >>"$LOG_FILE" 2>&1 || true

# CPU frequency: with a kernel whose default governor scales (schedutil), keep a
# 500 MHz floor so interrupt-heavy paths (USB HID, network) stay responsive; the
# lowest OPP is the 24 MHz crystal. Kernels left on the userspace governor never
# change frequency, so nothing is done there.
set_cpufreq_floor() {
    local policy=/sys/devices/system/cpu/cpufreq/policy0 floor=500000
    [ -r "$policy/scaling_governor" ] || return 0
    [ "$(cat "$policy/scaling_governor" 2>/dev/null)" = "schedutil" ] || return 0
    grep -qw "$floor" "$policy/scaling_available_frequencies" 2>/dev/null || return 0
    echo "$floor" >"$policy/scaling_min_freq" 2>/dev/null &&
        echo "$(date) - CPU frequency floor set to ${floor} kHz (schedutil)" >>"$LOG_FILE"
}
set_cpufreq_floor

# ensure /bin/sh points to bash
shell_target=$(readlink /bin/sh)
if [ "$shell_target" != "bash" ] && [ "$shell_target" != "/bin/bash" ]; then
    echo "Updating /bin/sh to point to bash..." >>"$LOG_FILE"
    ln -sf bash /bin/sh
    sleep 3
    systemctl reboot
fi

check_firmware_update

"${SCRIPTS_ROOT}/gen_hw_info.sh" >>"$LOG_FILE" 2>&1
"${SCRIPTS_ROOT}/gpio.sh" start >>"$LOG_FILE" 2>&1

if [ -f /dev/shm/reset_in_progress.lock ]; then
    rm -f /dev/shm/reset_in_progress.lock
fi

if [ -e "/sys/class/usb_role/8000000.dwc3-role-switch/role" ]; then
    echo "device" >/sys/class/usb_role/8000000.dwc3-role-switch/role
fi

# Auto-restore Wi-Fi connection on boot if previously configured
if [ -s /etc/kvm/wifi.conf ] || [ -s /etc/kvm/wifi_save ] || ( [ -f /etc/wpa_supplicant/wpa_supplicant.conf ] && grep -q 'network=' /etc/wpa_supplicant/wpa_supplicant.conf 2>/dev/null ); then
    echo "$(date) - Triggering Wi-Fi auto-connect on boot..." >>"$LOG_FILE"
    nohup "${SCRIPTS_ROOT}/wifi.sh" try_connect >>"$LOG_FILE" 2>&1 &
fi

load_ko /kvmcomm/ko/rotary_encoder.ko
load_ko /kvmcomm/ko/gpio_keys.ko
load_ko /kvmcomm/ko/f_udisp_drv.ko
unload_ko /kvmcomm/ko/lt6911_manage.ko

readonly HDMI_PASSTHROUGH_CONF="/etc/kvm/hdmi_passthrough"
readonly HDMI_LOCK_FILE="/run/kvm/hdmi_power.lock"

restore_and_load_lt6911() {
    local ins_params=""
    local force_width="" force_height="" force_fps=""
    read_numeric_param "/boot/force_width" force_width
    read_numeric_param "/boot/force_height" force_height
    read_numeric_param "/boot/force_fps" force_fps

    [ -n "$force_width" ] && [ -n "$force_height" ] && ins_params="force_width=$force_width force_height=$force_height"
    [ -n "$force_fps" ] && [ -n "$ins_params" ] && ins_params="$ins_params force_fps=$force_fps"
    [ -z "$ins_params" ] && [ -n "$force_fps" ] && ins_params="force_fps=$force_fps"

    local lt6911_ko
    lt6911_ko=$(pick_ko /kvmcomm/ko/lt6911_manage.ko)

    # Start the driver with loop-out already off when passthrough is disabled, so the
    # splitter's second output is never briefly on. Only a driver that knows the
    # parameter gets it: insmod refuses unknown parameters.
    if [ -f "$HDMI_PASSTHROUGH_CONF" ]; then
        case "$(tr -d ' \t\r\n' <"$HDMI_PASSTHROUGH_CONF")" in
        0 | off)
            if modinfo -p "$lt6911_ko" 2>/dev/null | grep -q '^loopout:'; then
                ins_params="${ins_params:+$ins_params }loopout=0"
            fi
            ;;
        esac
    fi

    if [ -n "$ins_params" ]; then
        echo "$(date) - Loading $lt6911_ko with params: $ins_params" >>"$LOG_FILE"
        insmod "$lt6911_ko" $ins_params || (sleep 1 && insmod "$lt6911_ko" $ins_params) || true
    else
        echo "$(date) - Loading $lt6911_ko with default parameters" >>"$LOG_FILE"
        insmod "$lt6911_ko" || (sleep 1 && insmod "$lt6911_ko") || true
    fi

    # Restore HDMI passthrough state only if hardware does not already match config.
    if [ -f "$HDMI_PASSTHROUGH_CONF" ]; then
        local pt_val cur_loop desired_loop=""
        pt_val=$(tr -d ' \t\r\n' <"$HDMI_PASSTHROUGH_CONF")
        cur_loop=$(tr -d ' \t\r\n' </proc/lt6911_info/loopout_power 2>/dev/null || true)
        if [ "$pt_val" = "0" ] || [ "$pt_val" = "off" ]; then
            desired_loop="off"
        elif [ "$pt_val" = "1" ] || [ "$pt_val" = "on" ]; then
            desired_loop="on"
        fi

        if [ -n "$desired_loop" ] && [ "$cur_loop" = "$desired_loop" ]; then
            echo "$(date) - HDMI passthrough already $desired_loop, skipping redundant HPD cycle" >>"$LOG_FILE"
        elif [ "$desired_loop" = "off" ]; then
            echo "$(date) - Restoring HDMI passthrough: disabled" >>"$LOG_FILE"
            echo 0 > /proc/lt6911_info/loopout_power 2>/dev/null || true
            echo 0 > /proc/lt6911_info/hdmi_power 2>/dev/null || true
            usleep 100000 2>/dev/null || sleep 0.1 2>/dev/null || true
            echo 1 > /proc/lt6911_info/hdmi_power 2>/dev/null || true
        elif [ "$desired_loop" = "on" ]; then
            echo "$(date) - Restoring HDMI passthrough: enabled" >>"$LOG_FILE"
            echo 0 > /proc/lt6911_info/hdmi_power 2>/dev/null || true
            usleep 100000 2>/dev/null || sleep 0.1 2>/dev/null || true
            echo 1 > /proc/lt6911_info/loopout_power 2>/dev/null || true
            echo 1 > /proc/lt6911_info/hdmi_power 2>/dev/null || true
        fi
    fi
}

mkdir -p /run/kvm
if command -v flock >/dev/null 2>&1; then
    (
        flock -x 9
        restore_and_load_lt6911
    ) 9>"$HDMI_LOCK_FILE"
else
    restore_and_load_lt6911
fi

# WireGuard needs firmware 1.0.12 or later. Take the version from its vX.Y.Z
# token: the old awk -F- '{print $5}' picked a date field of /boot/ver. A
# version that cannot be parsed (custom builds) loads the module, as
# check_firmware_update has already brought stock firmware up to date.
fw_ver=""
if [[ -f /boot/ver && "$(</boot/ver)" =~ v([0-9]+(\.[0-9]+)*) ]]; then
    fw_ver="${BASH_REMATCH[1]}"
fi
if [ -z "$fw_ver" ] || ! version_lt "$fw_ver" "1.0.12"; then
    load_ko /kvmcomm/ko/wireguard.ko
fi


start_kvm_vin

if [ ! -f "$SERVER_SEL_FILE_BOOT" ]; then
    echo "$SERVER_DEF" >"$SERVER_SEL_FILE_BOOT"
fi

if [ -e "$SERVER_SEL_FILE" ] && [ ! -L "$SERVER_SEL_FILE" ]; then
    mv -f "$SERVER_SEL_FILE" "$SERVER_SEL_FILE_BOOT"
fi

if [ ! -L "$SERVER_SEL_FILE" ] || [ "$(readlink -f "$SERVER_SEL_FILE")" != "$(readlink -f "$SERVER_SEL_FILE_BOOT")" ]; then
    ln -sf "$SERVER_SEL_FILE_BOOT" "$SERVER_SEL_FILE"
fi

server=$(<"$SERVER_SEL_FILE")
echo "$(date) - Use server -- $server" >>"$LOG_FILE"
case "$server" in
"nanokvm")
    start_nanokvm
    ;;
"pikvm")
    start_pikvm
    ;;
*)
    echo "$(date) - Unknown server...fix" >>"$LOG_FILE"
    echo "$SERVER_DEF" >"$SERVER_SEL_FILE"
    start_nanokvm
    ;;
esac

load_ko /kvmcomm/ko/fbtft.ko
echo 1 >/sys/class/backlight/backlight/bl_power
load_ko /kvmcomm/ko/fb_jd9853.ko
echo 0 >/sys/class/backlight/backlight/bl_power

# Arm the booted slot only after all kernel modules and services have come up
# without panicking, preserving BL1 automatic fallback on crash loops.
mark_booted_slot_good

# Check watched child without forking on steady-state iterations; verify /proc
# comm and non-zombie state so PID reuse or an unreaped child cannot fool it.
proc_alive() {
    local exe_name="$1" pid="${CHILD_PIDS[$1]:-}" comm="" stat="" state=""
    if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null &&
        IFS= read -r comm <"/proc/$pid/comm" 2>/dev/null &&
        [ "$comm" = "${exe_name:0:15}" ]; then
        if IFS= read -r stat <"/proc/$pid/stat" 2>/dev/null; then
            state="${stat##*) }"
            state="${state%% *}"
            if [ "$state" != "Z" ] && [ "$state" != "X" ]; then
                return 0
            fi
        fi
        wait "$pid" 2>/dev/null || true
    fi
    unset 'CHILD_PIDS[$exe_name]'
    if pid=$(pgrep -xo "$exe_name" 2>/dev/null) && [ -n "$pid" ]; then
        CHILD_PIDS["$exe_name"]=$pid
        return 0
    fi
    return 1
}

trap graceful_stop SIGTERM SIGINT

loop_count=0
while true; do
    # Every ~60 s (the loop sleeps 5 s).
    if [ $((loop_count++ % 12)) -eq 0 ]; then
        trim_logs
    fi
    for target in "${TARGETS[@]}"; do
        exe_name=${target%% *}
        exe_name=${exe_name##*/}
        if ! proc_alive "$exe_name"; then
            echo "$(date) - Restart: $target" >>"$LOG_FILE"
            # $target >>"$LOG_DIR/${exe_name}.log" 2>&1 &
            # CHILD_PIDS["$exe_name"]=$!

            if [ "$exe_name" = "kvm_vin" ]; then
                start_kvm_vin
            elif [ "$exe_name" = "kvm_ui" ]; then
                if [ ! -d "${LVDST}" ]; then
                    echo "gen lvsrcs..." >>"$LOG_FILE" 2>&1
                    ${LVSRCS_GEN_CMD} >>"$LOG_FILE" 2>&1
                fi
                "$SCRIPTS_ROOT"/gpio_write.sh 76 1 >>/dev/null 2>&1
                "$SCRIPTS_ROOT"/gpio_write.sh 76 0 >>/dev/null 2>&1
                "$SCRIPTS_ROOT"/gpio_write.sh 76 1 >>/dev/null 2>&1
                $(preview_shim_env ui) $target >>"$LOG_DIR/${exe_name}.log" 2>&1 &
            else
                $target >>"$LOG_DIR/${exe_name}.log" 2>&1 &
            fi

            pid=$!
            CHILD_PIDS["$exe_name"]=$pid
            echo "$(date) - Started $exe_name (PID:$pid, parent PID:$$)" >>"$LOG_FILE"

            if [ "${WAS_RESTARTED[$exe_name]:-no}" = "yes" ]; then
                FAIL_COUNTS["$exe_name"]=$((FAIL_COUNTS["$exe_name"] + 1))
            else
                FAIL_COUNTS["$exe_name"]=1
            fi
            WAS_RESTARTED["$exe_name"]="yes"

            if [ ${FAIL_COUNTS["$exe_name"]} -ge 3 ]; then
                # touch "$FACTORY_RESET_FLAG"
                exit 1
            fi
        else
            FAIL_COUNTS["$exe_name"]=0
            WAS_RESTARTED["$exe_name"]="no"
        fi
    done
    sleep 5 &
    wait $!
done

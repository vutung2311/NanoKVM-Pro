#!/bin/bash
# Idempotent boot/runtime power & streaming tuning for NanoKVM-Pro (AX630C):
# - Scale unused multimedia devfreq domains (vpp, gdc, vo) to 24 MHz and tdp
#   to 208 MHz (preserving LCD Live Preview headroom); cap venc at 416 MHz.
# - Initialize /dev/zram0 LZ4 compressed swap (25% RAM, clamped 64..256 MiB).
# - Enable TCP BBR congestion control when supported by the running kernel.
#
# No `set -e`: a missing sysfs/proc knob on an older kernel must not block the
# remaining tunings.

SYSFS_ROOT="${SYSFS_ROOT:-/sys}"
PROC_ROOT="${PROC_ROOT:-/proc}"
DEV_ZRAM="${DEV_ZRAM:-/dev/zram0}"
MKSWAP_BIN="${MKSWAP_BIN:-mkswap}"
SWAPON_BIN="${SWAPON_BIN:-swapon}"
SYSCTL_BIN="${SYSCTL_BIN:-sysctl}"

set_devfreq_hz() {
    local dev="$1"
    local target_hz="$2"
    local dir="$SYSFS_ROOT/class/devfreq/$dev"
    local cur=""

    [ -w "$dir/userspace/set_freq" ] && [ -r "$dir/available_frequencies" ] || return 0
    grep -qw "$target_hz" "$dir/available_frequencies" || return 0

    if [ -r "$dir/cur_freq" ]; then
        cur=$(cat "$dir/cur_freq" 2>/dev/null)
        [ "$cur" = "$target_hz" ] && return 0
    fi

    if printf '%s\n' "$target_hz" > "$dir/userspace/set_freq" 2>/dev/null; then
        echo "power_tune: $dev -> ${target_hz} Hz"
    fi
}

setup_zram() {
    local zram_sys="$SYSFS_ROOT/block/zram0"
    local mem_kb target_kb target_bytes cur_size cur_swappiness

    [ -d "$zram_sys" ] && [ -e "$DEV_ZRAM" ] || return 0

    if [ -r "$PROC_ROOT/swaps" ] &&
        awk -v dev="$DEV_ZRAM" 'NR > 1 && $1 == dev {found=1; exit} END {exit !found}' "$PROC_ROOT/swaps"; then
        return 0
    fi

    [ -r "$PROC_ROOT/meminfo" ] || return 0
    mem_kb=$(awk '/^MemTotal:/ {print $2; exit}' "$PROC_ROOT/meminfo")
    [ -n "$mem_kb" ] && [ "$mem_kb" -gt 0 ] 2>/dev/null || return 0

    target_kb=$(( mem_kb / 4 ))
    [ "$target_kb" -lt 65536 ] && target_kb=65536
    [ "$target_kb" -gt 262144 ] && target_kb=262144
    target_bytes=$(( target_kb * 1024 ))

    cur_size=$(cat "$zram_sys/disksize" 2>/dev/null)
    [ -n "$cur_size" ] || cur_size=0

    if [ "$cur_size" = "0" ]; then
        if [ -w "$zram_sys/comp_algorithm" ] && grep -qw lz4 "$zram_sys/comp_algorithm"; then
            echo lz4 > "$zram_sys/comp_algorithm" 2>/dev/null || true
        fi
        echo "$target_bytes" > "$zram_sys/disksize" 2>/dev/null || return 1
        "$MKSWAP_BIN" "$DEV_ZRAM" >/dev/null || return 1
    fi

    if ! "$SWAPON_BIN" -p 100 "$DEV_ZRAM" 2>/dev/null; then
        if [ "$cur_size" != "0" ]; then
            "$MKSWAP_BIN" "$DEV_ZRAM" >/dev/null || return 1
            "$SWAPON_BIN" -p 100 "$DEV_ZRAM" || return 1
        else
            return 1
        fi
    fi

    if [ -r "$PROC_ROOT/sys/vm/swappiness" ]; then
        cur_swappiness=$(cat "$PROC_ROOT/sys/vm/swappiness" 2>/dev/null)
        if [ "$cur_swappiness" != "60" ]; then
            "$SYSCTL_BIN" -w vm.swappiness=60 >/dev/null || true
        fi
    fi

    echo "power_tune: activated $DEV_ZRAM (${target_kb} KiB, prio 100)"
}

setup_tcp_bbr() {
    local avail="$PROC_ROOT/sys/net/ipv4/tcp_available_congestion_control"
    local cur_file="$PROC_ROOT/sys/net/ipv4/tcp_congestion_control"
    local cur=""

    [ -r "$avail" ] && grep -qw bbr "$avail" || return 0

    if [ -r "$cur_file" ]; then
        cur=$(cat "$cur_file" 2>/dev/null)
        [ "$cur" = "bbr" ] && return 0
    fi

    if "$SYSCTL_BIN" -w net.ipv4.tcp_congestion_control=bbr >/dev/null; then
        echo "power_tune: tcp_congestion_control -> bbr"
    fi
}

set_devfreq_hz 4403000.vpp 24000000
set_devfreq_hz 4404000.gdc 24000000
set_devfreq_hz 4407000.vo 24000000
set_devfreq_hz 4405000.tdp 208000000
set_devfreq_hz 4010000.venc 416000000

setup_zram
setup_tcp_bbr

exit 0

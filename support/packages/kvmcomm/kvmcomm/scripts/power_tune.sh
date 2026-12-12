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
TC_BIN="${TC_BIN:-tc}"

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

set_sysctl_exact() {
    local key="$1" proc_rel="$2" value="$3"
    local path="$PROC_ROOT/sys/$proc_rel" cur=""

    [ -r "$path" ] || return 0
    cur=$(cat "$path" 2>/dev/null)
    [ "$cur" = "$value" ] && return 0

    if "$SYSCTL_BIN" -w "${key}=${value}" >/dev/null; then
        echo "power_tune: $key -> $value"
    fi
}

set_sysctl_min() {
    local key="$1" proc_rel="$2" min_value="$3"
    local path="$PROC_ROOT/sys/$proc_rel" cur=""

    [ -r "$path" ] || return 0
    cur=$(cat "$path" 2>/dev/null)
    [ "$cur" -eq "$cur" ] 2>/dev/null || return 0
    [ "$cur" -lt "$min_value" ] || return 0

    if "$SYSCTL_BIN" -w "${key}=${min_value}" >/dev/null; then
        echo "power_tune: $key -> $min_value"
    fi
}

setup_tcp_bbr() {
    local avail="$PROC_ROOT/sys/net/ipv4/tcp_available_congestion_control"

    [ -r "$avail" ] && grep -qw bbr "$avail" || return 0
    set_sysctl_exact net.ipv4.tcp_congestion_control net/ipv4/tcp_congestion_control bbr
}

setup_network_tuning() {
    local avail="$PROC_ROOT/sys/net/ipv4/tcp_available_congestion_control"
    local qdisc_info=""

    # Keep wlan0 on lightweight default qdisc instead of 257x fq_codel hash tables.
    set_sysctl_exact net.core.default_qdisc net/core/default_qdisc pfifo_fast
    set_sysctl_min net.core.rmem_max net/core/rmem_max 1048576
    set_sysctl_min net.core.wmem_max net/core/wmem_max 1048576
    set_sysctl_exact net.ipv4.tcp_notsent_lowat net/ipv4/tcp_notsent_lowat 131072
    set_sysctl_exact net.ipv4.tcp_slow_start_after_idle net/ipv4/tcp_slow_start_after_idle 0

    # Pair BBR with sch_fq pacing on wired eth0 only (never touch wlan0's 257 TXQs).
    [ -d "$SYSFS_ROOT/class/net/eth0" ] || return 0
    [ -r "$avail" ] && grep -qw bbr "$avail" || return 0
    command -v "$TC_BIN" >/dev/null 2>&1 || return 0

    qdisc_info=$("$TC_BIN" qdisc show dev eth0 2>/dev/null) || return 0
    case "$qdisc_info" in
        *"qdisc fq "*) return 0 ;;
    esac

    if "$TC_BIN" qdisc replace dev eth0 root fq 2>/dev/null; then
        echo "power_tune: eth0 qdisc -> fq"
    fi
}

set_irq_affinity_cpu() {
    local irq_name="$1"
    local target_cpu="$2"
    local irq_num=""
    local affinity_file=""
    local cur_cpu=""

    [ -r "$PROC_ROOT/interrupts" ] || return 0
    [ -d "$SYSFS_ROOT/devices/system/cpu/cpu${target_cpu}" ] || return 0

    irq_num=$(awk -v name="$irq_name" '$1 ~ /^[0-9]+:$/ && $NF == name { sub(/:$/, "", $1); print $1; exit }' "$PROC_ROOT/interrupts" 2>/dev/null)
    [ -n "$irq_num" ] || return 0

    affinity_file="$PROC_ROOT/irq/${irq_num}/smp_affinity_list"
    [ -w "$affinity_file" ] || return 0

    read -r cur_cpu < "$affinity_file" 2>/dev/null || return 0
    if [ "$cur_cpu" = "$target_cpu" ]; then
        return 0
    fi

    if printf '%s\n' "$target_cpu" > "$affinity_file" 2>/dev/null; then
        echo "power_tune: irq ${irq_num} (${irq_name}) -> cpu${target_cpu}"
    fi
}

setup_irq_affinity() {
    # Balance Wi-Fi SDIO, Ethernet, and VENC encoder interrupts onto CPU1
    # while leaving CPU0 for audio timer, LCD SPI/DMA, eMMC, USB, and GPIO TE.
    set_irq_affinity_cpu mmc2 1
    set_irq_affinity_cpu eth0 1
    set_irq_affinity_cpu ax_venc 1
}

set_devfreq_hz 4403000.vpp 24000000
set_devfreq_hz 4404000.gdc 24000000
set_devfreq_hz 4407000.vo 24000000
set_devfreq_hz 4405000.tdp 208000000
set_devfreq_hz 4010000.venc 416000000

setup_zram
setup_tcp_bbr
setup_network_tuning
setup_irq_affinity

exit 0

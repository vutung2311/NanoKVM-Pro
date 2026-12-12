#!/bin/sh
set -e

BOOT_DIR="${BOOT_DIR:-/boot}"

if [ -z "${RESOLV_CONF:-}" ]; then
    if [ -e "${BOOT_DIR}/resolv.conf" ]; then
        RESOLV_CONF="/etc/resolv.conf.dhcp"
    else
        RESOLV_CONF="/etc/resolv.conf"
    fi
fi

usage() {
    echo "Usage: $0 {config_file|has_config|clear_dns|apply} <iface> [--no-dad]" >&2
    exit 1
}

clean_line() {
    printf '%s\n' "$1" | tr -d '\r' | sed 's/#.*//;s/^[[:space:]]*//;s/[[:space:]]*$//'
}

config_file() {
    _iface="$1"
    [ -n "$_iface" ] || return 1
    case "$_iface" in
        wlan*)
            if [ -f "${BOOT_DIR}/wifi.nodhcp" ]; then
                printf '%s\n' "${BOOT_DIR}/wifi.nodhcp"
                return 0
            fi
            ;;
    esac
    if [ -f "${BOOT_DIR}/eth.nodhcp" ]; then
        printf '%s\n' "${BOOT_DIR}/eth.nodhcp"
        return 0
    fi
    return 1
}

valid_ipv4() {
    _ip="$1"
    case "$_ip" in
        ""|*[!0-9.]*|.*|*.|*..*) return 1 ;;
    esac
    (
        IFS=.
        set -- $_ip
        [ $# -eq 4 ] || exit 1
        for _oct in "$1" "$2" "$3" "$4"; do
            [ -n "$_oct" ] || exit 1
            case "$_oct" in
                0?*) exit 1 ;;
            esac
            [ "$_oct" -ge 0 ] 2>/dev/null && [ "$_oct" -le 255 ] 2>/dev/null || exit 1
        done
        if [ "$1" -eq 0 ] && [ "$2" -eq 0 ] && [ "$3" -eq 0 ] && [ "$4" -eq 0 ]; then
            exit 1
        fi
        if [ "$1" -eq 127 ]; then
            exit 1
        fi
        exit 0
    )
}

calc_gw() {
    _addr="$1"
    _netid="$2"
    (
        IFS=. read -r a b c d <<EOF
$_addr
EOF
        ipnum=$(( (a << 24) + (b << 16) + (c << 8) + d ))
        mask=$(( (0xFFFFFFFF << (32 - _netid)) & 0xFFFFFFFF ))
        gwnum=$(( (ipnum & mask) | 1 ))
        printf '%d.%d.%d.%d\n' \
            "$(( (gwnum >> 24) & 255 ))" \
            "$(( (gwnum >> 16) & 255 ))" \
            "$(( (gwnum >> 8) & 255 ))" \
            "$(( gwnum & 255 ))"
    )
}

ip_on_other_iface() {
    _addr="$1"
    _iface="$2"
    ip -4 -o addr show 2>/dev/null | awk -v addr="$_addr" -v iface="$_iface" '
        {
            a = $4
            sub(/\/.*/, "", a)
            if ($2 != iface && a == addr) {
                found = 1
                exit 0
            }
        }
        END { exit(found ? 0 : 1) }
    '
}

ip_is_occupied() {
    _addr="$1"
    _iface="$2"

    if command -v arping >/dev/null 2>&1; then
        if arping -V 2>&1 | grep -qi iputils; then
            _rc=0
            arping -D -q -f -c 2 -w 2 -I "$_iface" "$_addr" >/dev/null 2>&1 || _rc=$?
            [ "$_rc" -eq 1 ] && return 0
            return 1
        else
            if arping -S 0.0.0.0 -c 2 -C 1 -i "$_iface" "$_addr" >/dev/null 2>&1; then
                return 0
            fi
            return 1
        fi
    else
        if ping -c 1 -W 1 -I "$_iface" "$_addr" >/dev/null 2>&1; then
            return 0
        fi
        return 1
    fi
}

send_garp() {
    _addr="$1"
    _iface="$2"
    if command -v arping >/dev/null 2>&1; then
        if arping -V 2>&1 | grep -qi iputils; then
            arping -U -q -c 1 -I "$_iface" "$_addr" >/dev/null 2>&1 || true
        else
            arping -A -c 1 -i "$_iface" "$_addr" >/dev/null 2>&1 || true
        fi
    fi
}

clear_dns() {
    _iface="$1"
    [ -n "$_iface" ] || return 0
    if command -v resolvectl >/dev/null 2>&1; then
        resolvectl revert "$_iface" >/dev/null 2>&1 || true
    fi
    if [ -e "$RESOLV_CONF" ] && [ -w "$RESOLV_CONF" ]; then
        _tmp=$(mktemp) || return 0
        grep -vE "# $_iface\$" "$RESOLV_CONF" > "$_tmp" 2>/dev/null || true
        cat "$_tmp" > "$RESOLV_CONF" 2>/dev/null || true
        rm -f "$_tmp"
    fi
    return 0
}

set_dns() {
    _dev="$1"
    shift
    if command -v resolvectl >/dev/null 2>&1 && resolvectl dns "$_dev" "$@" >/dev/null 2>&1; then
        return 0
    fi
    clear_dns "$_dev"
    if [ ! -e "$RESOLV_CONF" ]; then
        touch "$RESOLV_CONF" 2>/dev/null || return 0
    fi
    [ -w "$RESOLV_CONF" ] || return 0
    for _ns in "$@"; do
        printf 'nameserver %s # %s\n' "$_ns" "$_dev" >> "$RESOLV_CONF" 2>/dev/null || true
    done
    return 0
}

apply_static_ip() {
    _iface="$1"
    _no_dad=0
    if [ "${2:-}" = "--no-dad" ]; then
        _no_dad=1
    fi

    _cfg=$(config_file "$_iface") || return 1

    while IFS= read -r _raw_line || [ -n "$_raw_line" ]; do
        _line=$(clean_line "$_raw_line")
        [ -z "$_line" ] && continue

        set -- $_line
        _inet="${1:-}"
        _gw="${2:-}"
        if [ $# -ge 2 ]; then
            shift 2
            _dns_tokens="$*"
        elif [ $# -ge 1 ]; then
            shift 1
            _dns_tokens=""
        else
            continue
        fi

        case "$_inet" in
            */*)
                _addr=${_inet%/*}
                _netid=${_inet#*/}
                ;;
            *)
                echo "static_ip: skipping invalid CIDR '$_inet'" >&2
                continue
                ;;
        esac

        if ! valid_ipv4 "$_addr"; then
            echo "static_ip: skipping invalid IP '$_addr'" >&2
            continue
        fi

        case "$_netid" in
            ""|*[!0-9]*)
                echo "static_ip: skipping invalid prefix '$_netid'" >&2
                continue
                ;;
        esac
        if [ "$_netid" -lt 1 ] || [ "$_netid" -gt 32 ]; then
            echo "static_ip: skipping out-of-range prefix '$_netid'" >&2
            continue
        fi

        if [ -z "$_gw" ]; then
            if [ "$_netid" -gt 30 ]; then
                echo "static_ip: skipping '$_inet' (gateway required for /$_netid)" >&2
                continue
            fi
            _gw=$(calc_gw "$_addr" "$_netid")
        elif ! valid_ipv4 "$_gw"; then
            echo "static_ip: skipping invalid gateway '$_gw'" >&2
            continue
        fi

        _dns_list=""
        _bad_dns=0
        if [ -n "$_dns_tokens" ]; then
            for _d in $_dns_tokens; do
                if ! valid_ipv4 "$_d"; then
                    echo "static_ip: skipping line with invalid DNS '$_d'" >&2
                    _bad_dns=1
                    break
                fi
                _dns_list="${_dns_list:+$_dns_list }$_d"
            done
        fi
        [ "$_bad_dns" -eq 1 ] && continue
        [ -z "$_dns_list" ] && _dns_list="$_gw"

        if ip_on_other_iface "$_addr" "$_iface"; then
            echo "static_ip: $_addr is already assigned on another interface, skipping" >&2
            continue
        fi

        if [ "$_no_dad" -eq 0 ] && ip_is_occupied "$_addr" "$_iface"; then
            echo "static_ip: $_addr is occupied on $_iface, skipping" >&2
            continue
        fi

        case "$_iface" in
            wlan*) _metric=600 ;;
            *) _metric=100 ;;
        esac

        ip -4 addr flush dev "$_iface" 2>/dev/null || true
        ip addr replace "$_inet" brd + dev "$_iface"
        ip route del default dev "$_iface" 2>/dev/null || true
        ip route replace default via "$_gw" dev "$_iface" metric "$_metric"
        # shellcheck disable=SC2086
        set_dns "$_iface" $_dns_list
        send_garp "$_addr" "$_iface"
        return 0
    done < "$_cfg"

    return 1
}

cmd="${1:-}"
iface="${2:-}"
[ -n "$cmd" ] && [ -n "$iface" ] || usage

case "$cmd" in
    config_file)
        config_file "$iface"
        ;;
    has_config)
        config_file "$iface" >/dev/null
        ;;
    clear_dns)
        clear_dns "$iface"
        ;;
    apply)
        apply_static_ip "$iface" "${3:-}"
        ;;
    *)
        usage
        ;;
esac

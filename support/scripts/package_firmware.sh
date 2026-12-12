#!/usr/bin/env bash
set -euo pipefail

# -----------------------------------------------------------------------------
# NanoKVM-Pro In-System Firmware Package Builder & Flasher
# Produces: axera_firmware_v<VERSION>.tar.gz
# Compatible with: WebUI manual update, REST API, /kvmcomm/scripts/firmware_update.sh
# -----------------------------------------------------------------------------

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" &>/dev/null && pwd -P)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." &>/dev/null && pwd -P)"

SUPPORT_DIR="${REPO_ROOT}/support"
KERNEL_DIR="${SUPPORT_DIR}/kernel"
LINUX_SRC="${KERNEL_DIR}/linux/linux-4.19.125"
BASE_FIRMWARE_DIR="${SUPPORT_DIR}/base_firmware"
BASE_AXP="${BASE_FIRMWARE_DIR}/20260529_NanoKVMPro_1_0_15.axp"
DIST_DIR="${REPO_ROOT}/build_dist"

SIGNED_BOOT="${KERNEL_DIR}/boot_signed.bin"
SIGNED_DTB="${KERNEL_DIR}/AX630C_emmc_arm64_k419_sipeed_nanokvm_signed.dtb"

VERSION="${VERSION:-1.2.15}"
OUTPUT_TAR="${DIST_DIR}/axera_firmware_v${VERSION}.tar.gz"

# ANSI Colors
RED="\033[31;1m"
GREEN="\033[32;1m"
YELLOW="\033[33;1m"
CYAN="\033[36;1m"
RESET="\033[0m"

get_kernel_release() {
    bash "${SCRIPT_DIR}/build_kernel.sh" kver
}

build_firmware_package() {
    local out_tar="${1:-${OUTPUT_TAR}}"
    local kver
    kver=$(get_kernel_release)
    local build_date
    build_date=$(date +"%Y-%m-%d")

    echo -e "${CYAN}==================================================================${RESET}"
    echo -e "${CYAN}==> Packaging In-System Firmware Update: axera_firmware_v${VERSION}.tar.gz${RESET}"
    echo -e "${CYAN}    Kernel Version: ${kver} | Build Date: ${build_date}${RESET}"
    echo -e "${CYAN}==================================================================${RESET}"

    # Locate or build signed kernel artifacts
    if [[ ! -f "${SIGNED_BOOT}" && -f "${DIST_DIR}/boot_signed.bin" ]]; then
        SIGNED_BOOT="${DIST_DIR}/boot_signed.bin"
    fi
    if [[ ! -f "${SIGNED_DTB}" && -f "${DIST_DIR}/AX630C_emmc_arm64_k419_sipeed_nanokvm_signed.dtb" ]]; then
        SIGNED_DTB="${DIST_DIR}/AX630C_emmc_arm64_k419_sipeed_nanokvm_signed.dtb"
    fi

    if [[ ! -f "${SIGNED_BOOT}" || ! -f "${SIGNED_DTB}" ]]; then
        echo -e "${YELLOW}[!] Signed kernel artifacts missing. Building kernel first...${RESET}"
        bash "${SCRIPT_DIR}/build_kernel.sh" build
        # Re-check locations after build
        [[ -f "${SIGNED_BOOT}" ]] || SIGNED_BOOT="${DIST_DIR}/boot_signed.bin"
        [[ -f "${SIGNED_DTB}" ]] || SIGNED_DTB="${DIST_DIR}/AX630C_emmc_arm64_k419_sipeed_nanokvm_signed.dtb"
    fi

    if [[ ! -f "${SIGNED_BOOT}" || ! -f "${SIGNED_DTB}" ]]; then
        echo -e "${RED}[✗] Kernel build failed to produce signed artifacts.${RESET}" >&2
        exit 1
    fi

    local uboot_blob="${SUPPORT_DIR}/blobs/bootloader/u-boot_signed.bin"
    local stage_dir
    stage_dir=$(mktemp -d -t nanokvm_fw_pkg_XXXXXX)
    mkdir -p "${stage_dir}/firmware" "${stage_dir}/overlay/boot"

    # 1. Stage Firmware Binaries
    echo -e "${CYAN}[+] Staging signed kernel, DTB, and U-Boot...${RESET}"
    cp -f "${SIGNED_BOOT}" "${stage_dir}/firmware/boot_signed.bin"
    cp -f "${SIGNED_DTB}" "${stage_dir}/firmware/AX630C_emmc_arm64_k419_sipeed_nanokvm_signed.dtb"

    if [[ -f "${uboot_blob}" ]]; then
        cp -f "${uboot_blob}" "${stage_dir}/firmware/u-boot_signed.bin"
    elif [[ -f "${BASE_AXP}" ]]; then
        python3 -c "
import zipfile
with zipfile.ZipFile('${BASE_AXP}') as z:
    with open('${stage_dir}/firmware/u-boot_signed.bin', 'wb') as f:
        f.write(z.read('u-boot_signed.bin'))
"
    else
        echo -e "${RED}[✗] U-Boot binary not found at ${uboot_blob} or in base AXP.${RESET}" >&2
        rm -rf "${stage_dir}"
        exit 1
    fi

    # 2. Stage Version Metadata, KVMComm Scripts & NanoKVM Application (Server + Web UI)
    echo -e "${CYAN}[+] Staging boot version metadata & application payload...${RESET}"
    mkdir -p "${stage_dir}/overlay/boot" \
             "${stage_dir}/overlay/kvmcomm/scripts" \
             "${stage_dir}/overlay/kvmapp/server/web" \
             "${stage_dir}/overlay/kvmapp/scripts"
    # Note: Do NOT copy support/blobs/bootfs here. Factory bootfs blobs contain
    # first_time_boot, check_resize2fs, and stock configs which clobber live user
    # WiFi/network configs and trigger destructive first-boot initialization.
    echo "nanokvm-pro-${build_date}-v${VERSION}" > "${stage_dir}/overlay/boot/ver"
    echo "${VERSION}" > "${stage_dir}/overlay/kvmapp/version"

    # Ensure NanoKVM-Server and Web UI dist are built before staging
    if [[ ! -f "${REPO_ROOT}/server/NanoKVM-Server" || ! -f "${REPO_ROOT}/web/dist/index.html" ]]; then
        echo -e "${YELLOW}[!] Application artifacts missing; running 'make build' first...${RESET}"
        make -C "${REPO_ROOT}" build
    fi

    echo -e "${CYAN}[+] Staging NanoKVM-Server & Web UI into overlay/kvmapp...${RESET}"
    cp -f "${REPO_ROOT}/server/NanoKVM-Server" "${stage_dir}/overlay/kvmapp/server/NanoKVM-Server"
    chmod 755 "${stage_dir}/overlay/kvmapp/server/NanoKVM-Server"
    cp -af "${REPO_ROOT}/web/dist/." "${stage_dir}/overlay/kvmapp/server/web/"

    # Stage kvmapp helper scripts & CUA assets (excluding device_number and dl_lib symlinks
    # so live device identity is preserved and WebUI tar validator accepts all regular files)
    if [[ -d "${SUPPORT_DIR}/packages/nanokvmpro/kvmapp/scripts" ]]; then
        cp -af "${SUPPORT_DIR}/packages/nanokvmpro/kvmapp/scripts/." "${stage_dir}/overlay/kvmapp/scripts/"
    fi
    if [[ -d "${SUPPORT_DIR}/packages/nanokvmpro/kvmapp/cua" ]]; then
        mkdir -p "${stage_dir}/overlay/kvmapp/cua"
        cp -af "${SUPPORT_DIR}/packages/nanokvmpro/kvmapp/cua/." "${stage_dir}/overlay/kvmapp/cua/"
    fi

    # The LCD preview shim, built and copied into the package tree by 'make deb'
    # (firmware-pkg depends on it). kvmcomm.sh preloads it into kvm_vin and kvm_ui.
    local preview_shim="${SUPPORT_DIR}/packages/kvmcomm/kvmcomm/lib/libpreview_on_demand.so"
    if [[ ! -f "${preview_shim}" ]]; then
        echo -e "${RED}[✗] ${preview_shim} missing; run 'make deb' first.${RESET}" >&2
        rm -rf "${stage_dir}"
        exit 1
    fi
    install -D -m 644 "${preview_shim}" "${stage_dir}/overlay/kvmcomm/lib/libpreview_on_demand.so"

    # H.264/H.265 SPS VUI color-range/matrix shim preloaded into NanoKVM-Server.
    local venc_vui_shim="${SUPPORT_DIR}/packages/nanokvmpro/kvmapp/lib/libvenc_vui.so"
    if [[ ! -f "${venc_vui_shim}" ]]; then
        echo -e "${RED}[✗] ${venc_vui_shim} missing; run 'make deb' first.${RESET}" >&2
        rm -rf "${stage_dir}"
        exit 1
    fi
    install -D -m 644 "${venc_vui_shim}" "${stage_dir}/overlay/kvmapp/lib/libvenc_vui.so"

    # Stage KVMComm scripts & EDIDs directly from package source tree
    if [[ -d "${SUPPORT_DIR}/packages/kvmcomm/kvmcomm/scripts" ]]; then
        cp -af "${SUPPORT_DIR}/packages/kvmcomm/kvmcomm/scripts/." "${stage_dir}/overlay/kvmcomm/scripts/"
    fi
    if [[ -d "${SUPPORT_DIR}/packages/kvmcomm/kvmcomm/edid" ]]; then
        mkdir -p "${stage_dir}/overlay/kvmcomm/edid"
        cp -af "${SUPPORT_DIR}/packages/kvmcomm/kvmcomm/edid/." "${stage_dir}/overlay/kvmcomm/edid/"
    fi

    # Stage the sshd drop-in that lets the root password set from the web UI work over SSH.
    # Only this file: the rest of kvmcomm's system overlay is applied by its postinst, and
    # shipping it here would overwrite live /etc configuration on every update.
    local sshd_dropin="${SUPPORT_DIR}/packages/kvmcomm/kvmcomm/overlay/etc/ssh/sshd_config.d/10-nanokvm.conf"
    if [[ -f "${sshd_dropin}" ]]; then
        install -D -m 644 "${sshd_dropin}" "${stage_dir}/overlay/etc/ssh/sshd_config.d/10-nanokvm.conf"
    fi

    # Board init runs from kvm-board-init.service, pulled in by kvmcomm.service's
    # Wants= rather than an enable symlink, which this archive cannot carry.
    # Neither unit is a dpkg conffile, so a later kvmcomm upgrade replaces them
    # without a prompt. The device reboots after the update, which loads them.
    local unit
    for unit in kvmcomm.service kvm-board-init.service; do
        install -D -m 644 "${SUPPORT_DIR}/packages/kvmcomm/etc/systemd/system/${unit}" \
            "${stage_dir}/overlay/etc/systemd/system/${unit}"
    done

    # ifplugd drop-in that applies the per-device eth0 MAC (eth_mac.sh) before
    # ifplugd raises the link. Like the units above it is not a conffile, and
    # the reboot after the update loads it.
    install -D -m 644 "${SUPPORT_DIR}/packages/kvmcomm/etc/systemd/system/ifplugd.service.d/10-kvmcomm-mac.conf" \
        "${stage_dir}/overlay/etc/systemd/system/ifplugd.service.d/10-kvmcomm-mac.conf"

    # Also ship the ifplugd action script so OTA updates pick up static IP and
    # DHCP fixes alongside /kvmcomm/scripts/static_ip.sh and wifi.sh.
    install -D -m 755 "${SUPPORT_DIR}/packages/kvmcomm/kvmcomm/overlay/etc/ifplugd/action.d/kvmcomm" \
        "${stage_dir}/overlay/etc/ifplugd/action.d/kvmcomm"

    # Strip host Python bytecode caches and ensure no symlinks exist (update_artifact.go rejects non-regular files)
    find "${stage_dir}/overlay" -type d -name "__pycache__" -prune -exec rm -rf {} +
    find "${stage_dir}/overlay" -type f \( -name "*.pyc" -o -name "*.pyo" \) -delete
    if find "${stage_dir}" -type l | grep -q .; then
        echo -e "${RED}[✗] Symlinks detected in firmware staging directory (rejected by WebUI archive validator):${RESET}" >&2
        find "${stage_dir}" -type l >&2
        rm -rf "${stage_dir}"
        exit 1
    fi

    # Ensure executable permissions on all staged scripts and binaries
    find "${stage_dir}/overlay" -type f -name "*.sh" -exec chmod 755 {} +
    find "${stage_dir}/overlay" -type f -name "*.py" -exec chmod 755 {} +

    # 3. Stage Compiled Kernel Modules (via centralized build_kernel.sh stage-modules)
    echo -e "${CYAN}[+] Staging compiled kernel modules for ${kver}...${RESET}"
    bash "${SCRIPT_DIR}/build_kernel.sh" stage-modules "${stage_dir}/overlay"

    # 4. Generate b2sum Checksums
    echo -e "${CYAN}[+] Generating BLAKE2b (b2sum) integrity manifest...${RESET}"
    (
        cd "${stage_dir}"
        find firmware overlay -type f -print0 2>/dev/null | sort -z | xargs -0 -r b2sum > b2sum.txt
    )
    if [[ ! -s "${stage_dir}/b2sum.txt" ]]; then
        echo -e "${RED}[✗] Failed to generate valid b2sum integrity manifest.${RESET}" >&2
        rm -rf "${stage_dir}"
        exit 1
    fi

    # 5. Compress with gzip, not xz: the device's firmware_update.sh extracts with
    # plain `tar -xf`, which needs an external decompressor, and Jammy-based
    # images had no /usr/bin/xz ("xz: Cannot exec"). gzip is in every image.
    echo -e "${CYAN}[+] Compressing archive with gzip: ${out_tar}...${RESET}"
    mkdir -p "$(dirname "${out_tar}")"
    (
        cd "${stage_dir}"
        tar -I "gzip -9" -cf "${out_tar}" firmware overlay b2sum.txt
    )
    rm -rf "${stage_dir}"

    echo -e "${GREEN}[✓] In-system firmware update package created successfully:${RESET}"
    ls -lh "${out_tar}"
    echo -e "${CYAN}------------------------------------------------------------------${RESET}"
    echo -e "Ready for:"
    echo -e "  1. WebUI Update:  Upload in browser via ${CYAN}Settings -> System -> Update Firmware${RESET}"
    echo -e "  2. CLI Update:    ${CYAN}make firmware-flash IP=<device-ip>${RESET}"
    echo -e "  3. SSH Direct:    ${CYAN}scp ${out_tar} root@<IP>:/tmp/ && ssh root@<IP> '/kvmcomm/scripts/firmware_update.sh update /tmp/$(basename "${out_tar}")'${RESET}"
    echo -e "${CYAN}------------------------------------------------------------------${RESET}"
}

flash_firmware_package() {
    local target_host="${1:-}"
    local pkg_path="${2:-${OUTPUT_TAR}}"

    if [[ -z "${target_host}" ]]; then
        echo -e "${RED}Error: Target IP required for flashing firmware package.${RESET}" >&2
        echo -e "${YELLOW}Usage: $0 flash <IP_OR_HOSTNAME> [PACKAGE_PATH]${RESET}" >&2
        exit 1
    fi

    if [[ ! -f "${pkg_path}" ]]; then
        echo -e "${YELLOW}[!] Firmware package missing at ${pkg_path}. Building now...${RESET}"
        build_firmware_package "${pkg_path}"
    fi

    local pkg_name
    pkg_name=$(basename "${pkg_path}")

    echo -e "${CYAN}==================================================================${RESET}"
    echo -e "${CYAN}==> Triggering In-System Flashing on ${target_host}${RESET}"
    echo -e "${CYAN}    Package: ${pkg_name}${RESET}"
    echo -e "${CYAN}==================================================================${RESET}"

    # Verify device health before flashing
    bash "${SCRIPT_DIR}/build_kernel.sh" check "${target_host}" || {
        echo -e "${RED}[✗] Pre-flight device health check failed. Aborting flash.${RESET}" >&2
        exit 1
    }

    echo -e "${CYAN}==> Staging firmware package to root@${target_host}:/tmp/${pkg_name}...${RESET}"
    scp "${pkg_path}" "root@${target_host}:/tmp/${pkg_name}"

    echo -e "${CYAN}==> Executing native /kvmcomm/scripts/firmware_update.sh update on device...${RESET}"
    ssh "root@${target_host}" "
        set -euo pipefail
        /kvmcomm/scripts/firmware_update.sh update \"/tmp/${pkg_name}\"
        rm -f \"/tmp/${pkg_name}\"
    "

    echo -e "${GREEN}[✓] In-system firmware update completed on device!${RESET}"
    echo -e "${YELLOW}[*] Rebooting target device ${target_host}...${RESET}"
    ssh "root@${target_host}" "sync && reboot" || true
    echo -e "${GREEN}[✓] Device reboot initiated.${RESET}"
}

case "${1:-build}" in
    build|package|pkg)
        shift || true
        build_firmware_package "$@"
        ;;
    flash|deploy)
        shift
        flash_firmware_package "$@"
        ;;
    *)
        echo "Usage: $(basename "$0") [build [OUTPUT_TAR]|flash <IP> [PACKAGE_PATH]]"
        exit 1
        ;;
esac

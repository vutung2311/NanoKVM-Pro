#!/usr/bin/env python3
"""Host-side mock tests for static_ip.sh, ifplugd action.d/kvmcomm, and wifi.sh apply_ip.

Run: python3 -m unittest discover -s support/tests -v
"""
import os
import socket
import stat
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
STATIC_IP_SH = REPO_ROOT / "support/packages/kvmcomm/kvmcomm/scripts/static_ip.sh"
IFPLUGD_ACTION = REPO_ROOT / "support/packages/kvmcomm/kvmcomm/overlay/etc/ifplugd/action.d/kvmcomm"
WIFI_SH = REPO_ROOT / "support/packages/kvmcomm/kvmcomm/scripts/wifi.sh"


def write_exec(path: Path, content: str) -> None:
    path.write_text(textwrap.dedent(content).lstrip("\n"))
    path.chmod(0o755)


class StaticIPHarness:
    def __init__(self, root: Path, *, arping_mode: str = "habets", arping_rc: int = 1):
        self.root = root
        self.bin_dir = root / "bin"
        self.boot_dir = root / "boot"
        self.wpa_dir = root / "wpa_run"
        self.wifi_tmp = root / "wifi_tmp"
        self.resolv_conf = root / "resolv.conf"
        self.log_file = root / "calls.log"
        self.ip_addrs_file = root / "ip_addrs.txt"
        self.wpa_state_file = root / "wpa_state.txt"
        self.hostapd_active_file = root / "hostapd_active"

        self.bin_dir.mkdir()
        self.boot_dir.mkdir()
        self.wpa_dir.mkdir()
        self.wifi_tmp.mkdir()
        self.resolv_conf.write_text("nameserver 1.1.1.1 # existing\n")
        self.ip_addrs_file.write_text("")
        self.wpa_state_file.write_text("wpa_state=COMPLETED\n")

        self._install_mocks(arping_mode=arping_mode, arping_rc=arping_rc)

    def _install_mocks(self, *, arping_mode: str, arping_rc: int) -> None:
        write_exec(
            self.bin_dir / "ip",
            f"""
            #!/bin/sh
            echo "ip $*" >> "{self.log_file}"
            if [ "$1" = "-o" ] && [ "$2" = "link" ] && [ "$3" = "show" ]; then
                echo "2: eth0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500"
                echo "3: wlan0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500"
                exit 0
            fi
            if [ "$1" = "-4" ] && [ "$2" = "-o" ] && [ "$3" = "addr" ] && [ "$4" = "show" ]; then
                cat "{self.ip_addrs_file}"
                exit 0
            fi
            if [ "$1" = "-4" ] && [ "$2" = "a" ] && [ "$3" = "show" ]; then
                cat "{self.ip_addrs_file}"
                exit 0
            fi
            exit 0
            """,
        )

        if arping_mode == "habets":
            write_exec(
                self.bin_dir / "arping",
                f"""
                #!/bin/sh
                echo "arping $*" >> "{self.log_file}"
                if [ "$1" = "-V" ]; then
                    echo "ARPing 2.22, by Thomas Habets <thomas@habets.se>"
                    exit 0
                fi
                if [ "$1" = "-A" ]; then
                    exit 0
                fi
                exit {arping_rc}
                """,
            )
        elif arping_mode == "iputils":
            write_exec(
                self.bin_dir / "arping",
                f"""
                #!/bin/sh
                echo "arping $*" >> "{self.log_file}"
                if [ "$1" = "-V" ]; then
                    echo "arping from iputils 20250605"
                    exit 0
                fi
                if [ "$1" = "-U" ]; then
                    exit 0
                fi
                exit {arping_rc}
                """,
            )

        write_exec(
            self.bin_dir / "ping",
            f"""
            #!/bin/sh
            echo "ping $*" >> "{self.log_file}"
            exit 1
            """,
        )

        write_exec(
            self.bin_dir / "resolvectl",
            f"""
            #!/bin/sh
            echo "resolvectl $*" >> "{self.log_file}"
            exit 1
            """,
        )

        write_exec(
            self.bin_dir / "dhclient",
            f"""
            #!/bin/sh
            echo "dhclient $*" >> "{self.log_file}"
            exit 0
            """,
        )

        write_exec(
            self.bin_dir / "udhcpc",
            f"""
            #!/bin/sh
            echo "udhcpc $*" >> "{self.log_file}"
            exit 0
            """,
        )

        write_exec(
            self.bin_dir / "wpa_cli",
            f"""
            #!/bin/sh
            echo "wpa_cli $*" >> "{self.log_file}"
            cat "{self.wpa_state_file}"
            exit 0
            """,
        )

        write_exec(
            self.bin_dir / "pgrep",
            f"""
            #!/bin/sh
            if [ "$1" = "-x" ] && [ "$2" = "hostapd" ] && [ -e "{self.hostapd_active_file}" ]; then
                echo "1234"
                exit 0
            fi
            exit 1
            """,
        )

        write_exec(
            self.bin_dir / "pkill",
            f"""
            #!/bin/sh
            echo "pkill $*" >> "{self.log_file}"
            exit 0
            """,
        )

    def env(self) -> dict[str, str]:
        env = os.environ.copy()
        env["PATH"] = f"{self.bin_dir}:{env.get('PATH', '')}"
        env["BOOT_DIR"] = str(self.boot_dir)
        env["RESOLV_CONF"] = str(self.resolv_conf)
        env["STATIC_IP_SCRIPT"] = str(STATIC_IP_SH)
        env["WPA_CTRL_DIR"] = str(self.wpa_dir)
        env["WIFI_TMP_DIR"] = str(self.wifi_tmp)
        return env

    def log_lines(self) -> list[str]:
        if not self.log_file.exists():
            return []
        return self.log_file.read_text().splitlines()


class TestStaticIP(unittest.TestCase):
    def test_scripts_executable_and_valid_syntax(self):
        for script in (STATIC_IP_SH, IFPLUGD_ACTION):
            mode = script.stat().st_mode
            self.assertTrue(mode & stat.S_IXUSR, f"{script} must be executable")
            res = subprocess.run(["sh", "-n", str(script)], capture_output=True, text=True)
            self.assertEqual(res.returncode, 0, res.stderr)

        res = subprocess.run(["bash", "-n", str(WIFI_SH)], capture_output=True, text=True)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_apply_wlan0_from_eth_nodhcp_sets_gw_metric_and_dns(self):
        with tempfile.TemporaryDirectory() as td:
            h = StaticIPHarness(Path(td), arping_mode="habets", arping_rc=1)
            (h.boot_dir / "eth.nodhcp").write_text("192.168.88.18/24\n")

            res = subprocess.run(
                [str(STATIC_IP_SH), "apply", "wlan0"],
                env=h.env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)

            logs = h.log_lines()
            self.assertIn("arping -S 0.0.0.0 -c 2 -C 1 -i wlan0 192.168.88.18", logs)
            self.assertIn("ip -4 addr flush dev wlan0", logs)
            self.assertIn("ip addr replace 192.168.88.18/24 brd + dev wlan0", logs)
            self.assertIn("ip route replace default via 192.168.88.1 dev wlan0 metric 600", logs)
            self.assertIn("arping -A -c 1 -i wlan0 192.168.88.18", logs)

            resolv = h.resolv_conf.read_text()
            self.assertIn("nameserver 192.168.88.1 # wlan0\n", resolv)
            self.assertIn("nameserver 1.1.1.1 # existing\n", resolv)

    def test_wifi_nodhcp_precedence_over_eth_nodhcp(self):
        with tempfile.TemporaryDirectory() as td:
            h = StaticIPHarness(Path(td))
            (h.boot_dir / "eth.nodhcp").write_text("192.168.88.18/24\n")
            (h.boot_dir / "wifi.nodhcp").write_text("192.168.88.25/24\n")

            res = subprocess.run(
                [str(STATIC_IP_SH), "apply", "wlan0"],
                env=h.env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            logs = h.log_lines()
            self.assertIn("ip addr replace 192.168.88.25/24 brd + dev wlan0", logs)
            self.assertNotIn("ip addr replace 192.168.88.18/24 brd + dev wlan0", logs)

    def test_comments_crlf_custom_gw_and_dns(self):
        with tempfile.TemporaryDirectory() as td:
            h = StaticIPHarness(Path(td))
            (h.boot_dir / "eth.nodhcp").write_bytes(
                b"# full line comment\r\n"
                b"  \r\n"
                b"10.0.0.50/24 10.0.0.254 8.8.8.8 1.1.1.1 # inline comment\r\n"
            )

            res = subprocess.run(
                [str(STATIC_IP_SH), "apply", "wlan0"],
                env=h.env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            logs = h.log_lines()
            self.assertIn("ip addr replace 10.0.0.50/24 brd + dev wlan0", logs)
            self.assertIn("ip route replace default via 10.0.0.254 dev wlan0 metric 600", logs)
            resolv = h.resolv_conf.read_text()
            self.assertIn("nameserver 8.8.8.8 # wlan0\n", resolv)
            self.assertIn("nameserver 1.1.1.1 # wlan0\n", resolv)

    def test_skips_ip_assigned_to_other_local_interface(self):
        with tempfile.TemporaryDirectory() as td:
            h = StaticIPHarness(Path(td))
            h.ip_addrs_file.write_text("2: eth0    inet 192.168.88.18/24 brd 192.168.88.255 scope global eth0\n")
            (h.boot_dir / "eth.nodhcp").write_text("192.168.88.18/24\n192.168.88.19/24\n")

            res = subprocess.run(
                [str(STATIC_IP_SH), "apply", "wlan0"],
                env=h.env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            logs = h.log_lines()
            self.assertIn("ip addr replace 192.168.88.19/24 brd + dev wlan0", logs)
            self.assertNotIn("ip addr replace 192.168.88.18/24 brd + dev wlan0", logs)

    def test_iputils_arping_dad_codes(self):
        with tempfile.TemporaryDirectory() as td:
            # rc=1 -> occupied -> fails when only one entry exists
            h = StaticIPHarness(Path(td), arping_mode="iputils", arping_rc=1)
            (h.boot_dir / "eth.nodhcp").write_text("192.168.88.18/24\n")
            res = subprocess.run(
                [str(STATIC_IP_SH), "apply", "eth0"],
                env=h.env(),
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res.returncode, 0)

        with tempfile.TemporaryDirectory() as td:
            # rc=2 -> tool error -> must NOT falsely mark IP as occupied
            h = StaticIPHarness(Path(td), arping_mode="iputils", arping_rc=2)
            (h.boot_dir / "eth.nodhcp").write_text("192.168.88.18/24\n")
            res = subprocess.run(
                [str(STATIC_IP_SH), "apply", "eth0"],
                env=h.env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            logs = h.log_lines()
            self.assertIn("arping -D -q -f -c 2 -w 2 -I eth0 192.168.88.18", logs)
            self.assertIn("ip addr replace 192.168.88.18/24 brd + dev eth0", logs)
            self.assertIn("ip route replace default via 192.168.88.1 dev eth0 metric 100", logs)

    def test_ifplugd_action_static_and_dhcp(self):
        with tempfile.TemporaryDirectory() as td:
            h = StaticIPHarness(Path(td))
            (h.boot_dir / "eth.nodhcp").write_text("192.168.88.18/24\n")

            res = subprocess.run(
                [str(IFPLUGD_ACTION), "eth0", "up"],
                env=h.env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            logs = h.log_lines()
            self.assertIn("ip -4 addr flush dev eth0", logs)
            self.assertIn("ip addr replace 192.168.88.18/24 brd + dev eth0", logs)
            self.assertFalse(any(line.startswith("dhclient ") for line in logs))

            # Remove config and re-run up -> falls back to dhclient
            (h.boot_dir / "eth.nodhcp").unlink()
            h.log_file.unlink()
            res = subprocess.run(
                [str(IFPLUGD_ACTION), "eth0", "up"],
                env=h.env(),
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            logs = h.log_lines()
            self.assertIn("dhclient -v eth0", logs)

    def test_wifi_sh_apply_ip_states(self):
        with tempfile.TemporaryDirectory() as td:
            h = StaticIPHarness(Path(td))
            sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            try:
                sock.bind(str(h.wpa_dir / "wlan0"))
                (h.boot_dir / "eth.nodhcp").write_text("192.168.88.18/24\n")

                # 1. Completed association -> applies static IP
                res = subprocess.run(
                    [str(WIFI_SH), "apply_ip"],
                    env=h.env(),
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                logs = h.log_lines()
                self.assertIn("ip addr replace 192.168.88.18/24 brd + dev wlan0", logs)
                self.assertIn("ip route replace default via 192.168.88.1 dev wlan0 metric 600", logs)

                # 2. hostapd active -> skips apply_ip
                h.log_file.unlink()
                h.hostapd_active_file.write_text("1")
                res = subprocess.run(
                    [str(WIFI_SH), "apply_ip"],
                    env=h.env(),
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertEqual(h.log_lines(), ["ip -o link show"])
                h.hostapd_active_file.unlink()

                # 3. Not associated -> skips apply_ip
                h.wpa_state_file.write_text("wpa_state=SCANNING\n")
                res = subprocess.run(
                    [str(WIFI_SH), "apply_ip"],
                    env=h.env(),
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                self.assertFalse(any("addr replace" in line for line in h.log_lines()))

                # 4. Config removed while COMPLETED -> switches back to udhcpc
                h.wpa_state_file.write_text("wpa_state=COMPLETED\n")
                (h.boot_dir / "eth.nodhcp").unlink()
                h.log_file.unlink()
                res = subprocess.run(
                    [str(WIFI_SH), "apply_ip"],
                    env=h.env(),
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(res.returncode, 0, res.stderr)
                logs = h.log_lines()
                self.assertIn("ip -4 addr flush dev wlan0", logs)
                self.assertTrue(any(line.startswith("udhcpc -i wlan0 ") for line in logs))
            finally:
                sock.close()


if __name__ == "__main__":
    unittest.main()

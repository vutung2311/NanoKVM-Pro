#!/usr/bin/env python3
"""Host-side mock tests for kvmcomm/scripts/power_tune.sh.

Run: python3 -m unittest discover -s support/tests -v
"""
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "packages/kvmcomm/kvmcomm/scripts/power_tune.sh"

DEVFREQ_AVAIL = {
    "4403000.vpp": "24000000 208000000 312000000 375000000 416000000 500000000 533333333\n",
    "4404000.gdc": "24000000 208000000 312000000 375000000 416000000 500000000 533333333\n",
    "4405000.tdp": "24000000 208000000 312000000 375000000 416000000 500000000 533333333\n",
    "4407000.vo": "24000000 208000000 312000000 375000000 416000000 500000000 533333333\n",
    "4010000.venc": "208000000 312000000 375000000 416000000 500000000 533333333\n",
}


class PowerTuneHarness:
    def __init__(self, tmp: Path):
        self.root = tmp
        self.sys = tmp / "sys"
        self.proc = tmp / "proc"
        self.dev_zram = tmp / "dev_zram0"
        self.bin = tmp / "bin"
        self.log = tmp / "calls.log"
        self.sys.mkdir()
        self.proc.mkdir()
        self.bin.mkdir()
        self.stubs = {}
        for tool in ("mkswap", "swapon", "sysctl"):
            stub = self.bin / tool
            stub.write_text(
                f"#!/bin/sh\necho \"{tool} $*\" >> \"{self.log}\"\nexit 0\n"
            )
            stub.chmod(0o755)
            self.stubs[tool] = str(stub)

    def setup_devfreq(self, initial_freqs=None, sentinel="INITIAL"):
        base = self.sys / "class" / "devfreq"
        for dev, avail in DEVFREQ_AVAIL.items():
            ddir = base / dev
            udir = ddir / "userspace"
            udir.mkdir(parents=True)
            cur = (initial_freqs or {}).get(dev, "533333333")
            (ddir / "available_frequencies").write_text(avail)
            (ddir / "cur_freq").write_text(f"{cur}\n")
            (udir / "set_freq").write_text(sentinel)

    def setup_zram(self, mem_kb=773632, disksize=0, swaps_active=False, swappiness=100):
        zsys = self.sys / "block" / "zram0"
        zsys.mkdir(parents=True)
        (zsys / "comp_algorithm").write_text("[lzo] lz4 zstd \n")
        (zsys / "disksize").write_text(f"{disksize}\n")
        self.dev_zram.write_text("")

        (self.proc / "meminfo").write_text(f"MemTotal:       {mem_kb} kB\n")
        swaps = "Filename\t\t\t\tType\t\tSize\tUsed\tPriority\n"
        if swaps_active:
            swaps += f"{self.dev_zram}                               partition\t193404\t0\t100\n"
        (self.proc / "swaps").write_text(swaps)

        vmdir = self.proc / "sys" / "vm"
        vmdir.mkdir(parents=True)
        (vmdir / "swappiness").write_text(f"{swappiness}\n")

    def setup_tcp(self, avail="reno bbr cubic", cur="cubic"):
        ipv4 = self.proc / "sys" / "net" / "ipv4"
        ipv4.mkdir(parents=True)
        (ipv4 / "tcp_available_congestion_control").write_text(f"{avail}\n")
        (ipv4 / "tcp_congestion_control").write_text(f"{cur}\n")

    def run(self):
        env = os.environ.copy()
        env.update(
            {
                "SYSFS_ROOT": str(self.sys),
                "PROC_ROOT": str(self.proc),
                "DEV_ZRAM": str(self.dev_zram),
                "MKSWAP_BIN": self.stubs["mkswap"],
                "SWAPON_BIN": self.stubs["swapon"],
                "SYSCTL_BIN": self.stubs["sysctl"],
            }
        )
        return subprocess.run(
            ["bash", str(SCRIPT)],
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )

    def calls(self):
        if not self.log.exists():
            return []
        return [line for line in self.log.read_text().splitlines() if line.strip()]


class TestPowerTune(unittest.TestCase):
    def test_script_is_executable(self):
        mode = SCRIPT.stat().st_mode
        self.assertTrue(mode & stat.S_IXUSR)

    def test_applies_devfreq_zram_and_bbr(self):
        with tempfile.TemporaryDirectory() as td:
            h = PowerTuneHarness(Path(td))
            h.setup_devfreq()
            h.setup_zram(mem_kb=773632, disksize=0, swaps_active=False, swappiness=100)
            h.setup_tcp(avail="reno bbr cubic", cur="cubic")

            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)

            expected_devfreq = {
                "4403000.vpp": "24000000",
                "4404000.gdc": "24000000",
                "4407000.vo": "24000000",
                "4405000.tdp": "208000000",
                "4010000.venc": "416000000",
            }
            for dev, want in expected_devfreq.items():
                got = (h.sys / "class/devfreq" / dev / "userspace/set_freq").read_text().strip()
                self.assertEqual(got, want, msg=dev)

            zsys = h.sys / "block/zram0"
            self.assertEqual((zsys / "comp_algorithm").read_text().strip(), "lz4")
            self.assertEqual((zsys / "disksize").read_text().strip(), "198049792")

            self.assertEqual(
                h.calls(),
                [
                    f"mkswap {h.dev_zram}",
                    f"swapon -p 100 {h.dev_zram}",
                    "sysctl -w vm.swappiness=60",
                    "sysctl -w net.ipv4.tcp_congestion_control=bbr",
                ],
            )

    def test_zram_size_clamping(self):
        for mem_kb, want_bytes in ((131072, 65536 * 1024), (2097152, 262144 * 1024)):
            with tempfile.TemporaryDirectory() as td:
                h = PowerTuneHarness(Path(td))
                h.setup_zram(mem_kb=mem_kb, disksize=0, swaps_active=False, swappiness=60)
                res = h.run()
                self.assertEqual(res.returncode, 0, msg=res.stderr)
                got = int((h.sys / "block/zram0/disksize").read_text().strip())
                self.assertEqual(got, want_bytes)
                self.assertEqual(
                    h.calls(),
                    [
                        f"mkswap {h.dev_zram}",
                        f"swapon -p 100 {h.dev_zram}",
                    ],
                )

    def test_idempotent_second_run(self):
        with tempfile.TemporaryDirectory() as td:
            h = PowerTuneHarness(Path(td))
            targets = {
                "4403000.vpp": "24000000",
                "4404000.gdc": "24000000",
                "4407000.vo": "24000000",
                "4405000.tdp": "208000000",
                "4010000.venc": "416000000",
            }
            h.setup_devfreq(initial_freqs=targets, sentinel="UNTOUCHED")
            h.setup_zram(mem_kb=773632, disksize=198049792, swaps_active=True, swappiness=60)
            h.setup_tcp(avail="reno bbr cubic", cur="bbr")

            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(h.calls(), [])
            for dev in targets:
                got = (h.sys / "class/devfreq" / dev / "userspace/set_freq").read_text()
                self.assertEqual(got, "UNTOUCHED", msg=dev)

    def test_graceful_degradation_older_kernel(self):
        with tempfile.TemporaryDirectory() as td:
            h = PowerTuneHarness(Path(td))
            h.setup_tcp(avail="reno cubic", cur="cubic")
            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(h.calls(), [])


if __name__ == "__main__":
    unittest.main()

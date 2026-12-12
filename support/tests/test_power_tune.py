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
        self.tc_state = tmp / "tc_eth0"
        self.tc_bin = ""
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
        tc_stub = self.bin / "tc"
        tc_stub.write_text(
            "#!/bin/sh\n"
            "if [ \"$1\" = \"qdisc\" ] && [ \"$2\" = \"show\" ]; then\n"
            f"  [ -r \"{self.tc_state}\" ] && cat \"{self.tc_state}\" && exit 0\n"
            "  exit 1\n"
            "fi\n"
            f"echo \"tc $*\" >> \"{self.log}\"\n"
            "if [ \"$1\" = \"qdisc\" ] && [ \"$2\" = \"replace\" ] && [ \"$6\" = \"fq\" ]; then\n"
            f"  echo \"qdisc fq 8001: root refcnt 2 limit 10000p\" > \"{self.tc_state}\"\n"
            "fi\n"
            "exit 0\n"
        )
        tc_stub.chmod(0o755)
        self.stubs["tc"] = str(tc_stub)
        self.tc_bin = self.stubs["tc"]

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

    def setup_tcp(
        self,
        avail="reno bbr cubic",
        cur="cubic",
        default_qdisc="fq_codel",
        rmem_max=212992,
        wmem_max=212992,
        notsent_lowat=-1,
        slow_start=1,
        eth0=False,
        eth0_qdisc="qdisc pfifo_fast 0: root refcnt 2 bands 3\n",
    ):
        core = self.proc / "sys" / "net" / "core"
        ipv4 = self.proc / "sys" / "net" / "ipv4"
        core.mkdir(parents=True, exist_ok=True)
        ipv4.mkdir(parents=True, exist_ok=True)
        if default_qdisc is not None:
            (core / "default_qdisc").write_text(f"{default_qdisc}\n")
        if rmem_max is not None:
            (core / "rmem_max").write_text(f"{rmem_max}\n")
        if wmem_max is not None:
            (core / "wmem_max").write_text(f"{wmem_max}\n")
        (ipv4 / "tcp_available_congestion_control").write_text(f"{avail}\n")
        (ipv4 / "tcp_congestion_control").write_text(f"{cur}\n")
        if notsent_lowat is not None:
            (ipv4 / "tcp_notsent_lowat").write_text(f"{notsent_lowat}\n")
        if slow_start is not None:
            (ipv4 / "tcp_slow_start_after_idle").write_text(f"{slow_start}\n")
        if eth0:
            (self.sys / "class" / "net" / "eth0").mkdir(parents=True, exist_ok=True)
            if eth0_qdisc is not None:
                self.tc_state.write_text(eth0_qdisc)

    def setup_irqs(self, cpu1=True, initial="0-1"):
        if cpu1:
            (self.sys / "devices" / "system" / "cpu" / "cpu1").mkdir(parents=True, exist_ok=True)
        (self.proc / "interrupts").write_text(
            "           CPU0       CPU1\n"
            " 28:          0          0     GICv2 103 Level     eth0\n"
            " 30:     348928          0     GICv2  30 Level     axera_hrtimer\n"
            " 41:     780780          0     GICv2  88 Level     mmc2\n"
            " 49:    1525986          0     GICv2  95 Level     axera_dma_per\n"
            " 52:      57722          0     GICv2  59 Level     ax_venc\n"
        )
        for irq_num in ("28", "30", "41", "49", "52"):
            irq_dir = self.proc / "irq" / irq_num
            irq_dir.mkdir(parents=True, exist_ok=True)
            val = initial
            if irq_num in ("30", "49"):
                val = "UNTOUCHED"
            (irq_dir / "smp_affinity_list").write_text(f"{val}\n")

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
                "TC_BIN": self.tc_bin,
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
            h.setup_tcp(avail="reno bbr cubic", cur="cubic", eth0=True)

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
                    "sysctl -w net.core.default_qdisc=pfifo_fast",
                    "sysctl -w net.core.rmem_max=1048576",
                    "sysctl -w net.core.wmem_max=1048576",
                    "sysctl -w net.ipv4.tcp_notsent_lowat=131072",
                    "sysctl -w net.ipv4.tcp_slow_start_after_idle=0",
                    "tc qdisc replace dev eth0 root fq",
                ],
            )

    def test_applies_irq_affinity(self):
        with tempfile.TemporaryDirectory() as td:
            h = PowerTuneHarness(Path(td))
            h.setup_irqs(cpu1=True, initial="0-1")
            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            for irq_num in ("28", "41", "52"):
                self.assertEqual(
                    (h.proc / "irq" / irq_num / "smp_affinity_list").read_text().strip(),
                    "1",
                    msg=irq_num,
                )
            for irq_num in ("30", "49"):
                self.assertEqual(
                    (h.proc / "irq" / irq_num / "smp_affinity_list").read_text(),
                    "UNTOUCHED\n",
                    msg=irq_num,
                )
            self.assertIn("power_tune: irq 41 (mmc2) -> cpu1", res.stdout)
            self.assertIn("power_tune: irq 28 (eth0) -> cpu1", res.stdout)
            self.assertIn("power_tune: irq 52 (ax_venc) -> cpu1", res.stdout)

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
            h.setup_tcp(
                avail="reno bbr cubic",
                cur="bbr",
                default_qdisc="pfifo_fast",
                rmem_max=1048576,
                wmem_max=1048576,
                notsent_lowat=131072,
                slow_start=0,
                eth0=True,
                eth0_qdisc="qdisc fq 8001: root refcnt 2 limit 10000p\n",
            )
            h.setup_irqs(cpu1=True, initial="1 ")

            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(h.calls(), [])
            for dev in targets:
                got = (h.sys / "class/devfreq" / dev / "userspace/set_freq").read_text()
                self.assertEqual(got, "UNTOUCHED", msg=dev)
            for irq_num in ("28", "41", "52"):
                got_irq = (h.proc / "irq" / irq_num / "smp_affinity_list").read_text()
                self.assertEqual(got_irq, "1 \n", msg=irq_num)
            for irq_num in ("30", "49"):
                got_irq = (h.proc / "irq" / irq_num / "smp_affinity_list").read_text()
                self.assertEqual(got_irq, "UNTOUCHED\n", msg=irq_num)
            self.assertNotIn("power_tune: irq", res.stdout)

    def test_preserves_higher_rmem_wmem_and_skips_tc_without_bbr_or_tool(self):
        with tempfile.TemporaryDirectory() as td:
            h = PowerTuneHarness(Path(td))
            h.setup_tcp(
                avail="reno cubic",
                cur="cubic",
                default_qdisc="pfifo_fast",
                rmem_max=2097152,
                wmem_max=2097152,
                notsent_lowat=131072,
                slow_start=0,
                eth0=True,
            )
            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(h.calls(), [])

        with tempfile.TemporaryDirectory() as td:
            h = PowerTuneHarness(Path(td))
            h.tc_bin = "/nonexistent/tc"
            h.setup_tcp(
                avail="reno bbr cubic",
                cur="bbr",
                default_qdisc="pfifo_fast",
                rmem_max=2097152,
                wmem_max=2097152,
                notsent_lowat=131072,
                slow_start=0,
                eth0=True,
            )
            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(h.calls(), [])

    def test_graceful_degradation_older_kernel(self):
        with tempfile.TemporaryDirectory() as td:
            h = PowerTuneHarness(Path(td))
            h.setup_tcp(
                avail="reno cubic",
                cur="cubic",
                default_qdisc=None,
                rmem_max=None,
                wmem_max=None,
                notsent_lowat=None,
                slow_start=None,
            )
            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(h.calls(), [])

    def test_skips_irq_affinity_without_cpu1(self):
        with tempfile.TemporaryDirectory() as td:
            h = PowerTuneHarness(Path(td))
            h.setup_irqs(cpu1=False, initial="0")
            res = h.run()
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual((h.proc / "irq" / "41" / "smp_affinity_list").read_text().strip(), "0")
            self.assertEqual((h.proc / "irq" / "28" / "smp_affinity_list").read_text().strip(), "0")
            self.assertEqual((h.proc / "irq" / "52" / "smp_affinity_list").read_text().strip(), "0")


if __name__ == "__main__":
    unittest.main()

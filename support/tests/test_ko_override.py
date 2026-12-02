#!/usr/bin/env python3
"""Host-side mock tests for kvmcomm/scripts/ko_override.sh.

Run: python3 -m unittest discover -s support/tests -v
"""
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "packages/kvmcomm/kvmcomm/scripts/ko_override.sh"


def run_ko_func(mod_versions: dict[str, str], call: str) -> subprocess.CompletedProcess:
    """Invoke a function in ko_override.sh with a mocked modinfo binary."""
    with tempfile.TemporaryDirectory() as td:
        tmp = Path(td)
        bin_dir = tmp / "bin"
        bin_dir.mkdir()
        map_lines = [f"*{rel}*) echo '{ver}' ;;" for rel, ver in mod_versions.items()]
        modinfo = bin_dir / "modinfo"
        modinfo.write_text(
            "#!/bin/sh\n"
            "if [ \"$1\" != \"-F\" ] || [ \"$2\" != \"version\" ]; then exit 2; fi\n"
            "case \"$3\" in\n"
            + "\n".join(map_lines)
            + "\n*) exit 0 ;;\nesac\n"
        )
        modinfo.chmod(0o755)

        env = os.environ.copy()
        env["PATH"] = f"{bin_dir}:{env.get('PATH', '')}"
        return subprocess.run(
            ["bash", "-c", f'. "{SCRIPT}"; {call}'],
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )


class TestKoOverride(unittest.TestCase):
    def test_ko_override_ok_versions(self):
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            shipped = root / "shipped.ko"
            override = root / "override.ko"
            shipped.write_bytes(b"ship")
            override.write_bytes(b"over")

            # Equal version -> accepted
            res = run_ko_func(
                {"shipped.ko": "0.0.38", "override.ko": "0.0.38"},
                f'ko_override_ok "{override}" "{shipped}"',
            )
            self.assertEqual(res.returncode, 0)

            # Newer override -> accepted
            res = run_ko_func(
                {"shipped.ko": "0.0.38", "override.ko": "0.0.39"},
                f'ko_override_ok "{override}" "{shipped}"',
            )
            self.assertEqual(res.returncode, 0)

            # Older override -> rejected
            res = run_ko_func(
                {"shipped.ko": "0.0.38", "override.ko": "0.0.37"},
                f'ko_override_ok "{override}" "{shipped}"',
            )
            self.assertNotEqual(res.returncode, 0)

            # Missing override -> rejected
            res = run_ko_func(
                {"shipped.ko": "0.0.38"},
                f'ko_override_ok "{root / "missing.ko"}" "{shipped}"',
            )
            self.assertNotEqual(res.returncode, 0)

            # Missing shipped -> accepted
            res = run_ko_func(
                {"override.ko": "0.0.37"},
                f'ko_override_ok "{override}" "{root / "missing_ship.ko"}"',
            )
            self.assertEqual(res.returncode, 0)

    def test_ko_select_module_slot_isolation(self):
        with tempfile.TemporaryDirectory() as td:
            base = Path(td)
            kver = "4.19.125"
            (base / "ko").mkdir()
            (base / f"ko_{kver}").mkdir()
            (base / f"ko_{kver}_slotB").mkdir()

            shipped = base / "ko/lt6911_manage.ko"
            shared_over = base / f"ko_{kver}/lt6911_manage.ko"
            slotb_over = base / f"ko_{kver}_slotB/lt6911_manage.ko"
            shipped.write_bytes(b"ship")
            shared_over.write_bytes(b"shared")
            slotb_over.write_bytes(b"slotb")

            versions = {
                "/ko/lt6911_manage.ko": "0.0.38",
                f"/ko_{kver}/lt6911_manage.ko": "0.0.39",
                f"/ko_{kver}_slotB/lt6911_manage.ko": "0.0.38",
            }

            # Slot B prefers ko_<kver>_slotB even when shared/shipped versions differ
            res = run_ko_func(versions, f'ko_select_module "{shipped}" "{kver}" "B" "{base}"')
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(res.stdout.strip(), str(slotb_over))

            # Slot A completely ignores ko_<kver>_slotB and uses newer shared override
            res = run_ko_func(versions, f'ko_select_module "{shipped}" "{kver}" "A" "{base}"')
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(res.stdout.strip(), str(shared_over))

            # Empty slot also ignores ko_<kver>_slotB
            res = run_ko_func(versions, f'ko_select_module "{shipped}" "{kver}" "" "{base}"')
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(res.stdout.strip(), str(shared_over))

            # Slot A falls back to shipped if shared override is older or absent
            versions_old_shared = {
                "/ko/lt6911_manage.ko": "0.0.38",
                f"/ko_{kver}/lt6911_manage.ko": "0.0.37",
            }
            res = run_ko_func(
                versions_old_shared, f'ko_select_module "{shipped}" "{kver}" "A" "{base}"'
            )
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(res.stdout.strip(), str(shipped))


if __name__ == "__main__":
    unittest.main()

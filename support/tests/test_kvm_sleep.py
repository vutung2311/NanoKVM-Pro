#!/usr/bin/env python3
"""Host-side mock tests for kvmcomm/scripts/kvm_sleep.py (R9, R10).

Run: python3 support/tests/test_kvm_sleep.py
Needs no device; the proc files are a dict. kvm_sleep.py must import with
only the standard library (the image ships no aiofiles).
"""
import asyncio
import importlib.util
import os
import signal
import sys
import tempfile
import threading
import unittest
import weakref
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "packages/kvmcomm/kvmcomm/scripts/kvm_sleep.py"

def load():
    argv = sys.argv
    sys.argv = ["kvm_sleep.py", "--idle-timeout", "0"]
    try:
        spec = importlib.util.spec_from_file_location("kvm_sleep", SCRIPT)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
    finally:
        sys.argv = argv
    return mod


class FakeHw:
    def __init__(self, mod, **flags):
        self.flags = {"power": False, "hdmi_power": False, "loopout_power": False}
        self.flags.update(flags)
        self.fail = set()
        self.read_none = set()
        self.writes = []
        self._tmp = tempfile.TemporaryDirectory()
        weakref.finalize(self, self._tmp.cleanup)
        mod.PROC_DIR = self._tmp.name
        mod.HDMI_LOCK_PATH = os.path.join(self._tmp.name, "hdmi_power.lock")
        mod.HPD_LOW_SETTLE_SEC = 0.005
        mod.SOFT_WAKE_SETTLE_SEC = 0.005
        mod.SOFT_WAKE_LOCK_TIMEOUT = 0.03
        mod.COLD_WAKE_LOCK_TIMEOUT = 0.03
        mod._read_flag = self.read
        mod._write_flag = self.write
        mod._read_on = self.read_bool
        mod.wait_for_lt6911_ready = self.noop
        mod.wait_for_capture_signal = self.noop_true

    async def noop(self, *a, **k):
        return True

    async def noop_true(self, *a, **k):
        return True

    async def read(self, path):
        name = os.path.basename(path)
        if name in self.read_none:
            return None
        return self.flags.get(name)

    async def read_bool(self, path):
        return bool(await self.read(path))

    async def write(self, path, on):
        name = os.path.basename(path)
        if name in self.fail:
            raise OSError(5, "I/O error", path)
        self.writes.append((name, on))
        self.flags[name] = on


class FileIoTests(unittest.IsolatedAsyncioTestCase):
    """The real _read_text/_write_text helpers, against temp files."""

    async def asyncSetUp(self):
        self.mod = load()
        self.dir = tempfile.TemporaryDirectory()

    async def asyncTearDown(self):
        self.dir.cleanup()

    async def test_imports_without_aiofiles(self):
        self.assertNotIn("aiofiles", sys.modules)

    async def test_read_write_roundtrip(self):
        path = os.path.join(self.dir.name, "power")
        await self.mod._write_flag(path, True)
        self.assertEqual(await self.mod._read_text(path), "1")
        await self.mod._write_text(path, "on\n")
        self.assertTrue(await self.mod._read_on(path))

    async def test_write_error_on_close_propagates(self):
        # A proc write the driver rejects fails on close(); the caller must
        # see it so it never records a state the hardware did not take.
        class RejectOnClose:
            def __init__(self, *args, **kwargs):
                pass

            def __enter__(self):
                return self

            def write(self, data):
                return len(data)

            def __exit__(self, *exc):
                raise OSError(22, "Invalid argument")

        self.mod.open = RejectOnClose  # shadows the builtin for kvm_sleep only
        try:
            with self.assertRaises(OSError):
                await self.mod._write_flag("/proc/lt6911_info/power", True)
        finally:
            del self.mod.open

    async def test_io_runs_off_the_event_loop(self):
        seen = []
        real = self.mod._read_text_sync
        self.mod._read_text_sync = lambda p: (seen.append(threading.get_ident()), "x")[1]
        try:
            await self.mod._read_text("/unused")
        finally:
            self.mod._read_text_sync = real
        self.assertNotEqual(seen, [threading.get_ident()])


class ControllerTests(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.mod = load()
        self.pc = self.mod.PowerController()

    async def asyncTearDown(self):
        await self.pc.stop()

    async def test_stale_cache_does_not_skip(self):
        hw = FakeHw(self.mod, power=False, hdmi_power=False)
        await self.pc.start(initial_state=True)  # cache says on, hardware is off
        await self.pc.set(True)
        self.assertTrue(hw.flags["power"])
        self.assertTrue(hw.flags["hdmi_power"])

    async def test_redundant_request_writes_nothing(self):
        hw = FakeHw(self.mod, power=True, hdmi_power=True)
        await self.pc.start()
        await self.pc.set(True)
        self.assertEqual(hw.writes, [])

    async def test_splitter_dropped_externally_is_raised(self):
        hw = FakeHw(self.mod, power=True, hdmi_power=False)
        await self.pc.start()
        await self.pc.set(True)
        self.assertEqual(hw.writes, [("hdmi_power", True)])

    async def test_write_error_propagates_and_is_retried(self):
        hw = FakeHw(self.mod, power=True, hdmi_power=True)
        hw.fail.add("power")
        await self.pc.start()
        with self.assertRaises(OSError):
            await self.pc.set(False)
        self.assertIs(self.pc.failed_target, False)
        self.assertIsNone(self.pc._current_state)
        hw.fail.clear()
        await self.pc.set(False)
        self.assertIsNone(self.pc.failed_target)
        self.assertFalse(hw.flags["power"])

    async def test_off_keeps_splitter_with_passthrough(self):
        hw = FakeHw(self.mod, power=True, hdmi_power=True, loopout_power=True)
        await self.pc.start()
        await self.pc.set(False)
        self.assertFalse(hw.flags["power"])
        self.assertTrue(hw.flags["hdmi_power"])

    async def test_wait_for_capture_signal_requires_valid_mode(self):
        with tempfile.TemporaryDirectory() as tmp:
            self.mod.PROC_DIR = tmp
            for name, val in [
                ("status", "disappear\n"),
                ("width", "2560\n"),
                ("height", "1440\n"),
                ("fps", "59\n"),
            ]:
                with open(os.path.join(tmp, name), "w") as f:
                    f.write(val)
            # Stale width while status is disappear must not count as locked.
            self.assertFalse(await self.mod.wait_for_capture_signal(0.05, min_settle_sec=0.0))

            # status=stable but fps=0 must not count as locked.
            with open(os.path.join(tmp, "status"), "w") as f:
                f.write("stable\n")
            with open(os.path.join(tmp, "fps"), "w") as f:
                f.write("0\n")
            self.assertFalse(await self.mod.wait_for_capture_signal(0.05, min_settle_sec=0.0))

            # Valid non-zero mode with stable or new res locks immediately.
            with open(os.path.join(tmp, "fps"), "w") as f:
                f.write("59\n")
            self.assertTrue(await self.mod.wait_for_capture_signal(0.05, min_settle_sec=0.0))
            with open(os.path.join(tmp, "status"), "w") as f:
                f.write("new res\n")
            self.assertTrue(await self.mod.wait_for_capture_signal(0.05, min_settle_sec=0.0))

    async def test_soft_wake_timeout_runs_full_cold_reset(self):
        hw = FakeHw(self.mod, power=False, hdmi_power=True, loopout_power=True)
        outcomes = iter([False, True])

        async def mock_wait(*a, **k):
            return next(outcomes)

        self.mod.wait_for_capture_signal = mock_wait
        await self.pc.start()
        await self.pc.set(True)
        self.assertEqual(
            hw.writes,
            [
                ("power", True),
                ("hdmi_power", False),
                ("power", False),
                ("power", True),
                ("hdmi_power", True),
            ],
        )

    async def test_cold_wake_retries_once_when_unlocked(self):
        hw = FakeHw(self.mod, power=False, hdmi_power=False)

        async def never_lock(*a, **k):
            return False

        self.mod.wait_for_capture_signal = never_lock
        await self.pc.start()
        await self.pc.set(True)
        self.assertEqual(
            hw.writes,
            [
                ("hdmi_power", False),
                ("power", True),
                ("hdmi_power", True),
                ("hdmi_power", False),
                ("hdmi_power", True),
            ],
        )

    async def test_cold_wake_aborts_wait_when_sleep_queued(self):
        hw = FakeHw(self.mod, power=False, hdmi_power=False)
        sleep_task = None

        async def queue_sleep_during_wait(*a, **k):
            nonlocal sleep_task
            cancel_check = k.get("cancel_check")
            if sleep_task is None:
                sleep_task = asyncio.create_task(self.pc.set(False))
                await asyncio.sleep(0)
            return False if (cancel_check and cancel_check()) else False

        self.mod.wait_for_capture_signal = queue_sleep_during_wait
        await self.pc.start()
        await self.pc.set(True)
        self.assertIsNotNone(sleep_task)
        await sleep_task
        # No HPD retry fired while aborting to sleep; final state is asleep.
        self.assertEqual(
            hw.writes,
            [
                ("hdmi_power", False),
                ("power", True),
                ("hdmi_power", True),
                ("hdmi_power", False),
                ("power", False),
            ],
        )
        self.assertFalse(hw.flags["power"])
        self.assertFalse(hw.flags["hdmi_power"])

    async def test_passthrough_read_error_fails_safe_on_sleep(self):
        hw = FakeHw(self.mod, power=True, hdmi_power=True, loopout_power=True)
        hw.read_none.add("loopout_power")
        await self.pc.start()
        with self.assertRaises(OSError):
            await self.pc.set(False)
        self.assertIs(self.pc.failed_target, False)
        self.assertEqual(hw.writes, [])
        self.assertTrue(hw.flags["hdmi_power"])

    async def test_unknown_splitter_on_wake_does_not_short_circuit(self):
        hw = FakeHw(self.mod, power=True, hdmi_power=False)
        hw.read_none.add("hdmi_power")
        await self.pc.start()
        await self.pc.set(True)
        self.assertEqual(hw.writes, [("hdmi_power", True)])
        self.assertTrue(hw.flags["hdmi_power"])


class SigtermTests(unittest.TestCase):
    def test_sigterm_while_asleep_powers_on(self):
        mod = load()
        hw = FakeHw(mod, power=True, hdmi_power=True)
        tmp = tempfile.mkdtemp()
        mod.SOCKET_PATH = os.path.join(tmp, "sock")

        async def no_wait(*a, **k):
            return True

        async def idle():
            return False

        mod.wait_for_driver_ready = no_wait
        mod.is_venc_working = idle
        mod.is_strip_working = idle

        async def scenario():
            task = asyncio.ensure_future(mod.main())
            for _ in range(50):
                await asyncio.sleep(0.01)
                if os.path.exists(mod.SOCKET_PATH):
                    break
            await mod.set_power(False)  # device goes to sleep
            self.assertFalse(hw.flags["power"])
            os.kill(os.getpid(), signal.SIGTERM)
            await asyncio.wait_for(task, 5)

        asyncio.run(scenario())
        self.assertTrue(hw.flags["power"])
        self.assertTrue(hw.flags["hdmi_power"])
        self.assertFalse(os.path.exists(mod.SOCKET_PATH))


if __name__ == "__main__":
    unittest.main()

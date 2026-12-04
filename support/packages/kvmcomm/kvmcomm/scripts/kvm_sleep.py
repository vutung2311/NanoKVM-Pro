#!/usr/bin/env python3
import os
import errno
import signal
import time
import fcntl
import asyncio
import argparse
import contextlib
import logging
from typing import List, Tuple

parser = argparse.ArgumentParser()
parser.add_argument("--log-level", default="WARNING")
parser.add_argument(
    "--idle-timeout",
    type=float,
    default=30.0,
    help="Idle timeout in seconds before powering off HDMI (default: 30.0)",
)
args = parser.parse_args()

logging.basicConfig(
    level=getattr(logging, args.log_level.upper()),
    format='%(asctime)s [%(levelname)s] %(message)s',
    datefmt='%Y-%m-%d %H:%M:%S'
)
logger = logging.getLogger(__name__)

SOCKET_PATH = "/run/kvm/kvm_sleep_sock"

gstate = {
    "venc_act": False,
    "ui_ivps_act": False,
}
gstate_lock = asyncio.Lock()
_power_off_task: asyncio.Task | None = None
_venc_socket_wake_until: float = 0.0
VENC_WAKE_GRACE_SEC = 15.0


class SleepMsgType:
    venc_idle = 0
    venc_active = 1
    ui_ivps_idle = 2
    ui_ivps_active = 3


# File I/O runs in a worker thread so the event loop (which also serves the
# activity socket) never waits on it. Reads of these proc files are sub-ms, but
# a power write can block in the driver for tens to hundreds of ms (it waits
# for an in-flight I2C transaction, or cancel_delayed_work_sync). A thread
# pool is all an async-file library would do here; the stdlib needs no extra
# package in the image.
def _read_text_sync(path: str) -> str:
    with open(path, "r") as f:
        return f.read()


def _write_text_sync(path: str, data: str) -> None:
    # The with-block closes the file before returning, so an error the driver
    # reports on close (a rejected proc write) is raised here, not lost.
    with open(path, "w") as f:
        f.write(data)


async def _read_text(path: str) -> str:
    return await asyncio.to_thread(_read_text_sync, path)


async def _write_text(path: str, data: str) -> None:
    await asyncio.to_thread(_write_text_sync, path, data)


PROC_DIR = "/proc/lt6911_info"
HDMI_LOCK_PATH = "/run/kvm/hdmi_power.lock"
USB_GADGET_DIR = "/sys/kernel/config/usb_gadget/g0"
UDC_CLASS_DIR = "/sys/class/udc"


def _acquire_hdmi_lock_sync(path: str) -> int | None:
    try:
        parent = os.path.dirname(path)
        if parent:
            os.makedirs(parent, exist_ok=True)
        fd = os.open(path, os.O_CREAT | os.O_RDWR, 0o644)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
        except Exception:
            os.close(fd)
            raise
        return fd
    except OSError as e:
        logger.warning(f"Failed to acquire HDMI power lock {path}: {e}")
        return None


def _release_hdmi_lock_sync(fd: int) -> None:
    try:
        fcntl.flock(fd, fcntl.LOCK_UN)
    except OSError:
        pass
    try:
        os.close(fd)
    except OSError:
        pass


@contextlib.asynccontextmanager
async def _hdmi_lock():
    """Serialize multi-step HDMI/splitter GPIO transitions across processes."""
    fd = await asyncio.to_thread(_acquire_hdmi_lock_sync, HDMI_LOCK_PATH)
    try:
        yield
    finally:
        if fd is not None:
            await asyncio.to_thread(_release_hdmi_lock_sync, fd)


async def _write_flag(path: str, on: bool):
    # Errors propagate: the caller must not record a state the hardware never
    # reached. A proc write the driver rejects fails on close, which
    # _write_text surfaces here as an OSError.
    await _write_text(path, "1" if on else "0")


async def set_lt86102_power(on: bool):
    path = f"{PROC_DIR}/hdmi_power"
    try:
        await _write_flag(path, on)
    except FileNotFoundError:
        # Older lt6911_manage builds have no splitter control.
        logger.warning(f"{path} does not exist")


async def set_lt6911_power(on: bool):
    await _write_flag(f"{PROC_DIR}/power", on)


# Settling / verification timings for LT6911D and LT86102UXE.
LT6911_POR_SETTLE_SEC = 0.30
HPD_LOW_SETTLE_SEC = 0.50
RETRY_HPD_LOW_SETTLE_SEC = 1.0
SOFT_WAKE_SETTLE_SEC = 0.35
SOFT_WAKE_LOCK_TIMEOUT = 4.5
COLD_WAKE_LOCK_TIMEOUT = 6.0
COLD_WAKE_MAX_RETRIES = 1
RETRY_WAKE_LOCK_TIMEOUT = 4.5
USB_WAKE_BOUNCE_SEC = 2.0
USB_WAKE_LOCK_TIMEOUT = 6.0


async def wait_for_lt6911_ready(timeout_sec: float = 2.0) -> bool:
    """Allow LT6911 POR settle cleanly via kernel driver without raw I2C probing."""
    settle = min(LT6911_POR_SETTLE_SEC, max(timeout_sec, 0.0))
    if settle > 0:
        await asyncio.sleep(settle)
    return True


async def wait_for_driver_ready(timeout_sec: float = 30.0) -> bool:
    """Wait for lt6911_manage kernel module to be fully loaded and operational."""
    start = time.monotonic()
    initstate_path = "/sys/module/lt6911_manage/initstate"
    power_proc_path = f"{PROC_DIR}/power"

    logger.info("Waiting for lt6911_manage driver to be ready...")
    while time.monotonic() - start < timeout_sec:
        try:
            if os.path.exists(initstate_path) and os.path.exists(power_proc_path):
                content = (await _read_text(initstate_path)).strip()
                if content == "live":
                    logger.info("lt6911_manage driver is live and ready")
                    return True
        except Exception:
            pass
        await asyncio.sleep(0.5)

    logger.warning("Timed out waiting for lt6911_manage driver; proceeding anyway")
    return False


async def _read_flag(path: str) -> bool | None:
    """Read an on/off proc flag; None when it cannot be read."""
    try:
        content = await _read_text(path)
        return content.strip() == "on"
    except Exception as e:
        logger.error(f"Failed to read {path}: {e}")
        return None


_DEFAULT_READ_FLAG = _read_flag


async def _read_on(path: str) -> bool:
    return bool(await _read_flag(path))


async def get_lt6911_power() -> bool:
    return await _read_on(f"{PROC_DIR}/power")


async def get_lt86102_power() -> bool:
    return await _read_on(f"{PROC_DIR}/hdmi_power")


async def is_passthrough_on() -> bool:
    """HDMI loop-out enabled: a monitor may be fed through the LT86102 splitter."""
    return await _read_on(f"{PROC_DIR}/loopout_power")


async def _read_passthrough_state() -> bool:
    """Fail-safe loopout_power read: return False only when absent on legacy drivers."""
    path = f"{PROC_DIR}/loopout_power"
    val = await _read_flag(path)
    if val is not None:
        return val
    if _read_flag is _DEFAULT_READ_FLAG and not os.path.exists(path):
        return False
    raise OSError(errno.EIO, f"Failed to read {path}", path)


async def wait_for_capture_signal(
    timeout_sec: float,
    min_settle_sec: float = 0.0,
    cancel_check=None,
) -> bool:
    """Wait past POR settle until capture reports stable/new res with non-zero WxH@fps."""
    if cancel_check and cancel_check():
        return False
    if min_settle_sec > 0:
        await asyncio.sleep(min_settle_sec)
        if cancel_check and cancel_check():
            return False

    start = time.monotonic()
    while time.monotonic() - start < timeout_sec:
        if cancel_check and cancel_check():
            return False
        try:
            status = (await _read_text(f"{PROC_DIR}/status")).strip()
            width = int((await _read_text(f"{PROC_DIR}/width")).strip() or "0")
            height = int((await _read_text(f"{PROC_DIR}/height")).strip() or "0")
            try:
                fps = int((await _read_text(f"{PROC_DIR}/fps")).strip() or "0")
            except FileNotFoundError:
                fps = 1
            if status in ("stable", "new res") and width > 0 and height > 0 and fps > 0:
                return True
        except (OSError, ValueError):
            pass
        await asyncio.sleep(0.1)
    return False


async def _cold_reset_hdmi(
    skip_power_off: bool = False,
    low_settle_sec: float | None = None,
) -> None:
    """Run reboot-equivalent HPD and capture-chip reset (caller holds _hdmi_lock)."""
    settle = HPD_LOW_SETTLE_SEC if low_settle_sec is None else low_settle_sec
    await set_lt86102_power(False)
    if not skip_power_off:
        await set_lt6911_power(False)
        await asyncio.sleep(settle)
    await set_lt6911_power(True)
    await wait_for_lt6911_ready()
    await set_lt86102_power(True)


def _find_safe_soft_connect_path() -> str | None:
    """Return UDC soft_connect sysfs path only when an attached HID gadget can bounce safely."""
    try:
        udc_name = _read_text_sync(os.path.join(USB_GADGET_DIR, "UDC")).strip()
    except OSError:
        return None
    if not udc_name:
        return None

    udc_dir = os.path.join(UDC_CLASS_DIR, udc_name)
    try:
        state = _read_text_sync(os.path.join(udc_dir, "state")).strip()
    except OSError:
        return None
    if state not in ("configured", "suspended"):
        return None

    soft_connect = os.path.join(udc_dir, "soft_connect")
    if not os.path.exists(soft_connect):
        return None

    cfg_dir = os.path.join(USB_GADGET_DIR, "configs", "c.1")
    if not os.path.isdir(cfg_dir):
        return None

    has_hid = False
    try:
        entries = os.listdir(cfg_dir)
    except OSError:
        return None
    for name in entries:
        if name.startswith("hid."):
            has_hid = True
        elif name.startswith("mass_storage."):
            func_dir = os.path.join(cfg_dir, name)
            try:
                sub_entries = os.listdir(func_dir)
            except OSError:
                logger.warning(f"Skipping USB HID wake bounce: unreadable {func_dir}")
                return None
            for sub in sub_entries:
                if not sub.startswith("lun."):
                    continue
                try:
                    backing = _read_text_sync(os.path.join(func_dir, sub, "file")).strip()
                except OSError:
                    continue
                if backing:
                    logger.warning(
                        f"Skipping USB HID wake bounce: active mass_storage backing store ({backing})"
                    )
                    return None
    if not has_hid:
        return None

    return soft_connect


async def _bounce_usb_hid(cancel_check=None) -> bool:
    """Temporarily drop and re-assert D+ pull-up via soft_connect without unbinding f_hid."""
    if cancel_check and cancel_check():
        return False
    soft_connect = await asyncio.to_thread(_find_safe_soft_connect_path)
    if not soft_connect:
        return False

    logger.info(
        f"Bouncing USB gadget via {soft_connect} ({USB_WAKE_BOUNCE_SEC:.1f}s) to wake host"
    )
    try:
        await _write_text(soft_connect, "disconnect\n")
    except OSError as e:
        logger.warning(f"Failed to disconnect USB gadget via {soft_connect}: {e}")
        return False

    try:
        await asyncio.sleep(USB_WAKE_BOUNCE_SEC)
    finally:
        try:
            _write_text_sync(soft_connect, "connect\n")
        except OSError as e:
            logger.error(f"Failed to reconnect USB gadget via {soft_connect}: {e}")
    return True

class PowerController:
    """
    管理对底层上/下电操作的请求队列，单个 worker 串行执行实际操作。
    set(on) 为调用者提供 await 语义：直到请求被处理（已应用或判定为冗余）才返回。
    """

    def __init__(self):
        self._queue: asyncio.Queue[Tuple[bool, asyncio.Future]] = asyncio.Queue()
        self._task: asyncio.Task | None = None
        self._current_state: bool | None = None  # None 表示未知（未初始化）
        self._latest_requested: bool | None = None
        self._stopping = False
        # Last target whose hardware write failed; None once one succeeds.
        self.failed_target: bool | None = None

    def _should_abort_wait(self) -> bool:
        return self._stopping or self._latest_requested is False

    async def start(self, initial_state: bool | None = None):
        """启动 worker，可传入初始状态（如果已知）"""
        if initial_state is not None:
            self._current_state = initial_state
        if self._task is None:
            self._stopping = False
            self._latest_requested = None
            self._task = asyncio.create_task(self._worker())
            logger.info(f"PowerController started (initial_state={initial_state})")

    async def stop(self):
        """优雅停止 worker"""
        self._stopping = True
        if self._task:
            self._task.cancel()
            try:
                await self._task
            except asyncio.CancelledError:
                pass
            self._task = None
        # 使队列里未处理的 futures 失败返回，避免挂起 await
        while not self._queue.empty():
            try:
                _, fut = self._queue.get_nowait()
            except asyncio.QueueEmpty:
                break
            if not fut.done():
                fut.set_exception(
                    RuntimeError("PowerController stopped before handling request")
                )
        logger.info("PowerController stopped")

    async def set(self, on: bool):
        """
        请求设置电源到 on（True/False），等待直到该请求被 worker 处理（应用或跳过）。
        - 如果当前状态已等于 on，则立即返回（不会触发实际硬件操作）。
        - 如果队列中已有相同目标的未完成请求，则合并（共享结果）。
        """
        loop = asyncio.get_running_loop()
        fut = loop.create_future()
        self._latest_requested = on
        await self._queue.put((on, fut))
        return await fut  # 等待 worker 完成该请求

    # 内部 worker：取出一个请求后，drain 队列以取最新目标并合并 futures，随后执行一次真实的设置操作。
    async def _worker(self):
        try:
            while True:
                desired, fut = await self._queue.get()  # 等待至少一个请求
                futures: List[asyncio.Future] = [fut]

                # Drain queue，合并成最后一个 desired，并收集所有 futures
                while not self._queue.empty():
                    try:
                        d, f = self._queue.get_nowait()
                    except asyncio.QueueEmpty:
                        break
                    desired = d
                    futures.append(f)
                # No short-circuit on _current_state: the Go server and
                # kvmcomm.sh write the same proc files, so the cache can be
                # stale. _do_set reads the hardware and skips redundant work.
                # 执行真实的上/下电操作（在这里调用你的硬件操作函数）
                try:
                    logger.info(f"Setting power={'ON' if desired else 'OFF'}")
                    # 调用实际的硬件接口函数：把原先的 set_power 的实现放到 _do_set 中
                    await self._do_set(desired)
                    self._current_state = desired
                    self.failed_target = None
                    for f in futures:
                        if not f.done():
                            f.set_result(None)
                except Exception as e:
                    # Remember the target so monitor_activity_loop retries it.
                    self._current_state = None
                    self.failed_target = desired
                    # 任何异常都要通知等待者
                    for f in futures:
                        if not f.done():
                            f.set_exception(e)
                    # 也记录错误然后继续循环
                    logger.error(f"Failed to set power: {e}")
                finally:
                    if (
                        desired is False
                        and self._queue.empty()
                        and self._latest_requested is False
                    ):
                        self._latest_requested = None
                if self._stopping:
                    break
        except asyncio.CancelledError:
            # worker 被取消：把未完成 futures 都失败返回
            while not self._queue.empty():
                try:
                    _, fut = self._queue.get_nowait()
                except asyncio.QueueEmpty:
                    break
                if not fut.done():
                    fut.set_exception(RuntimeError("PowerController worker cancelled"))
            raise

    async def _do_set(self, on: bool):
        if on:
            soft_wake = False
            async with _hdmi_lock():
                capture = await _read_flag(f"{PROC_DIR}/power")
                splitter = await _read_flag(f"{PROC_DIR}/hdmi_power")
                if capture is True and splitter is True:
                    return
                if capture is True:
                    # Capture chip is up but the splitter (HPD) was dropped by
                    # another writer or failed to read: raise it so the source drives the link.
                    await set_lt86102_power(True)
                    return
                if splitter is True:
                    # Splitter stayed up for passthrough: power only the capture
                    # chip so the loop-out monitor keeps its picture.
                    await set_lt6911_power(True)
                    await wait_for_lt6911_ready()
                    soft_wake = True
                else:
                    # Cold wake (splitter off or unknown): full HPD low -> POR -> HPD high.
                    await _cold_reset_hdmi(skip_power_off=(capture is False))

            if soft_wake:
                if self._should_abort_wait():
                    return
                if await wait_for_capture_signal(
                    SOFT_WAKE_LOCK_TIMEOUT,
                    min_settle_sec=SOFT_WAKE_SETTLE_SEC,
                    cancel_check=self._should_abort_wait,
                ):
                    return
                if self._should_abort_wait():
                    return
                logger.info("No capture lock after soft wake; running full HDMI cold reset")
                async with _hdmi_lock():
                    if self._should_abort_wait():
                        return
                    await _cold_reset_hdmi(skip_power_off=False)

            ran_cold_retry = False
            for _attempt in range(COLD_WAKE_MAX_RETRIES):
                if self._should_abort_wait():
                    return
                if await wait_for_capture_signal(
                    COLD_WAKE_LOCK_TIMEOUT,
                    min_settle_sec=SOFT_WAKE_SETTLE_SEC,
                    cancel_check=self._should_abort_wait,
                ):
                    return
                if self._should_abort_wait():
                    return
                logger.info("No capture lock after cold wake; running full HDMI cold reset retry")
                async with _hdmi_lock():
                    if self._should_abort_wait():
                        return
                    capture = await _read_flag(f"{PROC_DIR}/power")
                    if capture is not True:
                        return
                    await _cold_reset_hdmi(
                        skip_power_off=False,
                        low_settle_sec=RETRY_HPD_LOW_SETTLE_SEC,
                    )
                    ran_cold_retry = True

            if not ran_cold_retry or self._should_abort_wait():
                return
            if await wait_for_capture_signal(
                RETRY_WAKE_LOCK_TIMEOUT,
                min_settle_sec=SOFT_WAKE_SETTLE_SEC,
                cancel_check=self._should_abort_wait,
            ):
                return
            async with _hdmi_lock():
                if self._should_abort_wait():
                    return
                capture = await _read_flag(f"{PROC_DIR}/power")
                if capture is not True:
                    return
            logger.info("No capture lock after HDMI cold reset retry; attempting USB HID soft_connect wake fallback")
            if await _bounce_usb_hid(cancel_check=self._should_abort_wait):
                if self._should_abort_wait():
                    return
                if await wait_for_capture_signal(
                    USB_WAKE_LOCK_TIMEOUT,
                    min_settle_sec=SOFT_WAKE_SETTLE_SEC,
                    cancel_check=self._should_abort_wait,
                ):
                    logger.info("Capture locked after USB HID soft_connect wake")
                else:
                    logger.warning("Capture still unlocked after USB HID soft_connect wake")
            return

        async with _hdmi_lock():
            capture = await _read_flag(f"{PROC_DIR}/power")
            splitter = await _read_flag(f"{PROC_DIR}/hdmi_power")
            passthrough = await _read_passthrough_state()
            if capture is False and (passthrough or splitter is False):
                return
            if passthrough:
                # Keep the splitter (and the loop-out monitor) running; only
                # the capture chip and the SoC video-in pipeline go idle.
                await set_lt6911_power(False)
            else:
                await set_lt86102_power(False)
                await set_lt6911_power(False)
        return


_power_controller = PowerController()


async def set_power(on: bool):
    return await _power_controller.set(on)


async def try_set_power(on: bool):
    """set_power for event paths: a failure is logged, and the monitor loop
    retries it (PowerController.failed_target)."""
    try:
        await set_power(on)
    except Exception as e:
        logger.error(f"Power {'ON' if on else 'OFF'} failed, will retry: {e}")


async def is_venc_working() -> bool:
    path = "/proc/ax_proc/venc"
    try:
        content = await _read_text(path)
        return "VENC CHN ATTR 1" in content
    except Exception:
        return False

async def is_strip_working() -> bool:
    path = "/etc/kvm/kvm_ui.toml"
    try:
        text = await _read_text(path)
    except Exception as e:
        return False

    in_strip = False
    for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith('#'):
            continue
        if line.startswith('[') and line.endswith(']'):
            in_strip = line[1:-1].strip().lower() == 'strip'
            continue
        if not in_strip:
            continue
        if '=' not in line:
            continue
        key, val = line.split('=', 1)
        key = key.strip().lower()
        val = val.strip()
        if key == 'state':
            if (val.startswith('"') and val.endswith('"')) or (val.startswith("'") and val.endswith("'")):
                val = val[1:-1].strip()
            v = val.lower()
            if v == 'true':
                return True
            else:
                return False
    return False

async def _delayed_power_off(delay: float):
    global _power_off_task
    try:
        logger.info(f"Idle detected, power-off scheduled in {delay:.1f}s")
        await asyncio.sleep(delay)
        should_power_off = False
        async with gstate_lock:
            if not any(gstate.values()):
                should_power_off = True
                logger.info("Idle timeout expired, turning power OFF")
            else:
                logger.info("Activity resumed before idle timeout expired; power-off aborted")
        if should_power_off:
            await try_set_power(False)
    except asyncio.CancelledError:
        logger.info("Power-off cancelled due to resumed activity")
    finally:
        async with gstate_lock:
            if _power_off_task is asyncio.current_task():
                _power_off_task = None


async def update_state(key: str, value: bool):
    global _power_off_task
    action = None  # None, "power_on", "power_off", or ("schedule_off", delay)
    async with gstate_lock:
        if gstate[key] == value:
            return
        gstate[key] = value
        need_active = any(gstate.values())
        logger.info(f"State changed: {key}={value}, need_power={'ON' if need_active else 'OFF'}")

        if need_active:
            if _power_off_task and not _power_off_task.done():
                _power_off_task.cancel()
                _power_off_task = None
            action = "power_on"
        else:
            if _power_off_task is None or _power_off_task.done():
                if args.idle_timeout > 0:
                    action = ("schedule_off", args.idle_timeout)
                else:
                    action = "power_off"

    if action == "power_on":
        await try_set_power(True)
    elif action == "power_off":
        await try_set_power(False)
    elif isinstance(action, tuple) and action[0] == "schedule_off":
        _power_off_task = asyncio.create_task(_delayed_power_off(action[1]))


async def _sync_activity_once():
    global _venc_socket_wake_until
    venc = await is_venc_working()
    ui = await is_strip_working()
    if venc:
        _venc_socket_wake_until = 0.0
    if venc != gstate["venc_act"]:
        if not venc and time.monotonic() < _venc_socket_wake_until:
            logger.debug("Ignoring venc_act=False poll during socket wake grace window")
        else:
            await update_state("venc_act", venc)
    if ui != gstate["ui_ivps_act"]:
        await update_state("ui_ivps_act", ui)


async def handle_client(reader: asyncio.StreamReader, writer: asyncio.StreamWriter):
    global _venc_socket_wake_until
    data = await reader.read(1024)
    if not data:
        writer.close()
        await writer.wait_closed()
        return

    for b in data:
        if b == SleepMsgType.venc_idle:
            _venc_socket_wake_until = 0.0
            await update_state("venc_act", False)
        elif b == SleepMsgType.venc_active:
            _venc_socket_wake_until = time.monotonic() + VENC_WAKE_GRACE_SEC
            await update_state("venc_act", True)
        elif b == SleepMsgType.ui_ivps_idle:
            await update_state("ui_ivps_act", False)
        elif b == SleepMsgType.ui_ivps_active:
            await update_state("ui_ivps_act", True)
        else:
            logger.warning(f"Received unknown message: {b}")

    writer.close()
    await writer.wait_closed()


async def monitor_activity_loop():
    """
    Periodically check video encoding pipeline (venc) and UI state.
    Provides a 60-second grace period on boot to allow host display negotiation.
    """
    global _power_off_task
    await asyncio.sleep(60)
    # The idle timer is otherwise armed only on an active->idle transition, so
    # a device nobody has viewed since boot would stay powered forever.
    async with gstate_lock:
        if not any(gstate.values()) and (_power_off_task is None or _power_off_task.done()):
            _power_off_task = asyncio.create_task(_delayed_power_off(max(args.idle_timeout, 0)))
    while True:
        try:
            if _power_controller.failed_target is not None:
                target = _power_controller.failed_target
                logger.info(f"Retrying failed power={'ON' if target else 'OFF'}")
                async with gstate_lock:
                    # Skip a stale OFF retry once activity has resumed.
                    stale = (not target) and any(gstate.values())
                if stale:
                    _power_controller.failed_target = None
                else:
                    await set_power(target)
            await _sync_activity_once()
        except asyncio.CancelledError:
            break
        except Exception as e:
            logger.debug(f"Error in monitor_activity_loop: {e}")
        await asyncio.sleep(3)


# Upper bound for the power-on on exit; systemd's stop timeout is longer, and
# kvm-sleep.service's ExecStopPost is the backstop if this is cut short.
EXIT_POWER_ON_TIMEOUT = 10.0


def _install_signal_handlers(main_task: asyncio.Task):
    """Turn SIGTERM/SIGINT into a cancel of main() so its finally runs.

    Without this, `systemctl stop kvm-sleep` while asleep killed Python
    before the power-on in finally, leaving the capture chip off.
    """
    loop = asyncio.get_running_loop()

    def _on_signal(signame: str):
        logger.info(f"Received {signame}, shutting down")
        main_task.cancel()

    for sig in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(sig, _on_signal, sig.name)


async def main():
    _install_signal_handlers(asyncio.current_task())

    server = None
    monitor_task = None
    try:
        os.makedirs(os.path.dirname(SOCKET_PATH), exist_ok=True)
        if os.path.exists(SOCKET_PATH):
            os.remove(SOCKET_PATH)

        server = await asyncio.start_unix_server(handle_client, path=SOCKET_PATH)
        logger.info(f"Server started on {SOCKET_PATH}")

        # Ensure lt6911_manage kernel module has completed initialization
        await wait_for_driver_ready()

        gstate["venc_act"] = await is_venc_working()
        gstate["ui_ivps_act"] = await is_strip_working()
        logger.info(f"Initial state: venc_act={gstate['venc_act']}, ui_ivps_act={gstate['ui_ivps_act']}")

        await _power_controller.start(initial_state=await _read_flag(f"{PROC_DIR}/power"))

        # Keep HDMI powered on at startup so host GPU detects monitor and establishes link
        try:
            await set_power(True)
        except Exception as e:
            logger.error(f"Initial power-on failed: {e}")

        monitor_task = asyncio.create_task(monitor_activity_loop())

        async with server:
            await server.serve_forever()
    except asyncio.CancelledError:
        pass
    finally:
        if monitor_task:
            monitor_task.cancel()
        if _power_off_task and not _power_off_task.done():
            _power_off_task.cancel()
            try:
                await _power_off_task
            except asyncio.CancelledError:
                pass
        if monitor_task:
            try:
                await monitor_task
            except asyncio.CancelledError:
                pass
        if server is not None:
            server.close()

        # Bypass the queue: the worker may never have started (signal during
        # startup) or may be mid-request.
        await _power_controller.stop()
        try:
            await asyncio.wait_for(_power_controller._do_set(True), EXIT_POWER_ON_TIMEOUT)
        except Exception as e:
            logger.error(f"Power-on at exit failed: {e}")

        if os.path.exists(SOCKET_PATH):
            os.remove(SOCKET_PATH)

        logger.info("Server stopped, socket cleaned")


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except KeyboardInterrupt:
        pass

import { useEffect, useRef } from 'react';
import { message } from 'antd';
import { useAtomValue, useSetAtom, useStore } from 'jotai';
import { useTranslation } from 'react-i18next';

import { MouseButtonSource, MouseReportRelative } from '@/lib/mouse.ts';
import { getScreenElement, inverseRotateDelta } from '@/lib/video-transform.ts';
import {
  isZoomScrollModeAtom,
  scrollDirectionAtom,
  scrollIntervalAtom,
  touchModeAtom
} from '@/jotai/mouse.ts';
import { videoModeAtom, videoParametersAtom, viewportZoomAtom } from '@/jotai/screen.ts';
import { useTouchDevice } from '@/hooks/useTouchDevice.ts';

import {
  isTouchEmulatedMouseEvent,
  notifyMouseButtonsReleased,
  registerMouseButtonHandler,
  registerMouseReleaseHandler,
  sendMouseRelease,
  sendMouseReport,
  trackTouchActivity
} from './lifecycle.ts';
import {
  isAnomalousRelativeDelta,
  RELATIVE_FLUSH_INTERVAL_MS,
  splitRelativeDelta
} from './relative-motion.ts';
import { createTouchGestureController } from './touch-gestures.ts';
import { MouseRelativeEvent } from './types.ts';
import { getWheelTicks } from './wheel.ts';

let supportsUnadjustedMovement = true;

interface PointerLockOptionsLike {
  unadjustedMovement?: boolean;
}

function requestStandardPointerLock(target: Element): void {
  try {
    const result = target.requestPointerLock() as unknown;
    if (result && typeof (result as Promise<unknown>).catch === 'function') {
      (result as Promise<unknown>).catch(() => {
        // Ignore SecurityError from rapid post-Esc re-clicks or detached elements.
      });
    }
  } catch {
    // Ignore synchronous errors from blocked lock requests.
  }
}

function requestPointerLockWithRawInput(
  target: Element,
  onPendingRawChange?: (pending: boolean) => void
): void {
  if (typeof target.requestPointerLock !== 'function') return;

  if (!supportsUnadjustedMovement) {
    onPendingRawChange?.(false);
    requestStandardPointerLock(target);
    return;
  }

  onPendingRawChange?.(true);
  try {
    const requestLock = target.requestPointerLock as (
      options?: PointerLockOptionsLike
    ) => unknown;
    const result = requestLock.call(target, { unadjustedMovement: true });
    if (result && typeof (result as Promise<unknown>).then === 'function') {
      (result as Promise<unknown>).then(
        () => {
          onPendingRawChange?.(false);
        },
        (err: unknown) => {
          onPendingRawChange?.(false);
          const name = (err as { name?: string } | null)?.name;
          if ((name === 'NotSupportedError' || name === 'TypeError') && supportsUnadjustedMovement) {
            supportsUnadjustedMovement = false;
            requestStandardPointerLock(target);
          }
        }
      );
    }
  } catch (err) {
    onPendingRawChange?.(false);
    const name = (err as { name?: string } | null)?.name;
    if ((name === 'NotSupportedError' || name === 'TypeError') && supportsUnadjustedMovement) {
      supportsUnadjustedMovement = false;
      requestStandardPointerLock(target);
    }
  }
}

export const Relative = () => {
  const { t } = useTranslation();
  const [messageApi, contextHolder] = message.useMessage();
  const isTouchDevice = useTouchDevice();

  const scrollDirection = useAtomValue(scrollDirectionAtom);
  const scrollInterval = useAtomValue(scrollIntervalAtom);
  const touchMode = useAtomValue(touchModeAtom);
  const videoMode = useAtomValue(videoModeAtom);
  const videoParameters = useAtomValue(videoParametersAtom);
  // Zoom is read/written through the store so pinch/pan doesn't re-render this layer.
  const store = useStore();
  const setIsZoomScrollMode = useSetAtom(isZoomScrollModeAtom);

  const mouseRef = useRef(new MouseReportRelative());
  const isLockedRef = useRef(false);
  const lastScrollTimeRef = useRef(0);

  const touchModeRef = useRef(touchMode);
  touchModeRef.current = touchMode;
  const scrollConfigRef = useRef({ direction: scrollDirection, interval: scrollInterval });
  scrollConfigRef.current = { direction: scrollDirection, interval: scrollInterval };
  const rotationRef = useRef(videoParameters.rotation);
  rotationRef.current = videoParameters.rotation;

  useEffect(() => {
    if (!isTouchDevice) {
      messageApi.open({
        key: 'requestPointer',
        type: 'info',
        content: t('mouse.requestPointer'),
        duration: 3,
        style: {
          marginTop: '40vh'
        }
      });
    }
  }, [isTouchDevice, messageApi, t]);

  useEffect(() => {
    const screenElement = getScreenElement();
    if (!screenElement) return;
    const screen = screenElement;
    const touchSurface = document.getElementById('screen-viewport') ?? (screen as HTMLElement);
    const supportsPointerLock = typeof screen.requestPointerLock === 'function';
    const isPointerLocked = () => !supportsPointerLock || document.pointerLockElement === screen;

    let pendingDeltaX = 0;
    let pendingDeltaY = 0;
    let flushTimerId: number | null = null;
    let lastFlushTime = 0;
    let lockAcquiredAt = 0;
    let pendingRawLock = false;

    function handleMouseEvent(event: MouseRelativeEvent): boolean {
      let report: Uint8Array;
      const mouse = mouseRef.current;

      switch (event.type) {
        case 'mousedown':
          mouse.buttonDown(event.button, event.source);
          report = mouse.buildButtonReport();
          break;
        case 'mouseup':
          mouse.buttonUp(event.button, event.source);
          report = mouse.buildButtonReport();
          break;
        case 'wheel':
          report = mouse.buildReport(0, 0, event.deltaY, event.deltaX || 0);
          break;
        case 'move':
          report = mouse.buildReport(event.deltaX, event.deltaY);
          break;
        default:
          report = mouse.buildReport(0, 0);
          break;
      }

      const sent = sendMouseReport('relative', report);
      if (!sent && (event.type === 'mouseup' || mouse.hasPressedButtons)) {
        releaseMouse(true);
      }
      return sent;
    }

    function handleContextMenu(event: Event) {
      event.preventDefault();
    }

    function clearPendingMove() {
      if (flushTimerId !== null) {
        clearTimeout(flushTimerId);
        flushTimerId = null;
      }
      pendingDeltaX = 0;
      pendingDeltaY = 0;
    }

    function flushMouseMove() {
      if (flushTimerId !== null) {
        clearTimeout(flushTimerId);
        flushTimerId = null;
      }

      // Send whole pixels; keep the sub-pixel remainder for the next flush.
      const dx = Math.round(pendingDeltaX);
      const dy = Math.round(pendingDeltaY);
      if (dx === 0 && dy === 0) {
        return;
      }

      pendingDeltaX -= dx;
      pendingDeltaY -= dy;
      lastFlushTime = performance.now();

      // A HID report carries at most ±127 per axis. Split large batches into
      // proportional steps instead of clamping, so fast flicks preserve distance and angle.
      for (const step of splitRelativeDelta(dx, dy)) {
        handleMouseEvent({ type: 'move', deltaX: step.dx, deltaY: step.dy });
      }
    }

    function scheduleMoveFlush() {
      if (flushTimerId !== null) return;

      const elapsed = performance.now() - lastFlushTime;
      if (elapsed >= RELATIVE_FLUSH_INTERVAL_MS) {
        flushMouseMove();
        return;
      }

      const delay = Math.max(1, Math.ceil(RELATIVE_FLUSH_INTERVAL_MS - elapsed));
      flushTimerId = window.setTimeout(flushMouseMove, delay);
    }

    function handleMouseClick(event: MouseEvent) {
      disableEvent(event);
      if (isTouchEmulatedMouseEvent(event)) return;

      if (supportsPointerLock && document.pointerLockElement !== screen) {
        requestPointerLockWithRawInput(screen, (pending) => {
          pendingRawLock = pending;
        });
      }
    }

    function handleMouseDown(e: MouseEvent) {
      disableEvent(e);
      if (isTouchEmulatedMouseEvent(e)) return;

      if (!isPointerLocked()) {
        if (e.button === 0) {
          requestPointerLockWithRawInput(screen, (pending) => {
            pendingRawLock = pending;
          });
        }
        return;
      }

      flushMouseMove();
      handleMouseEvent({ type: 'mousedown', button: e.button });
    }

    function handleMouseUp(e: MouseEvent) {
      disableEvent(e);
      if (isTouchEmulatedMouseEvent(e)) return;

      if (!isPointerLocked()) {
        if (mouseRef.current.hasPressedButtonsFrom('pointer')) {
          releaseButtonSource('pointer');
        }
        return;
      }

      flushMouseMove();
      handleMouseEvent({ type: 'mouseup', button: e.button });
    }

    function handleMouseMove(e: MouseEvent) {
      disableEvent(e);
      if (isTouchEmulatedMouseEvent(e)) return;
      if (!isPointerLocked()) return;

      const legacyEvent = e as MouseEvent & {
        mozMovementX?: number;
        mozMovementY?: number;
        webkitMovementX?: number;
        webkitMovementY?: number;
      };
      const x = e.movementX || legacyEvent.mozMovementX || legacyEvent.webkitMovementX || 0;
      const y = e.movementY || legacyEvent.mozMovementY || legacyEvent.webkitMovementY || 0;
      if (x === 0 && y === 0) return;

      const msSinceLock = lockAcquiredAt > 0 ? performance.now() - lockAcquiredAt : -1;
      if (isAnomalousRelativeDelta(x, y, msSinceLock)) return;

      const delta = inverseRotateDelta(x, y, rotationRef.current);

      pendingDeltaX += delta.x;
      pendingDeltaY += delta.y;
      scheduleMoveFlush();
    }

    function handleMouseWheel(e: WheelEvent) {
      disableEvent(e);
      if (!isPointerLocked()) return;

      const ticks = getWheelTicks(e, scrollConfigRef.current.direction);
      if (!ticks) {
        return;
      }

      const currentTime = Date.now();
      if (currentTime - lastScrollTimeRef.current < scrollConfigRef.current.interval) {
        return;
      }

      flushMouseMove();
      handleMouseEvent({ type: 'wheel', deltaY: ticks.deltaY, deltaX: ticks.deltaX });
      lastScrollTimeRef.current = currentTime;
    }

    const touchController = createTouchGestureController({
      getTouchMode: () => 'trackpad',
      getScrollConfig: () => scrollConfigRef.current,
      getZoom: () => store.get(viewportZoomAtom),
      setZoom: (next) => store.set(viewportZoomAtom, next),
      onRelativeMove: (dxCss, dyCss) => {
        const damping = 1 / Math.sqrt(Math.max(1, store.get(viewportZoomAtom).scale));
        const delta = inverseRotateDelta(dxCss * 1.6 * damping, dyCss * 1.6 * damping, rotationRef.current);
        pendingDeltaX += delta.x;
        pendingDeltaY += delta.y;
        scheduleMoveFlush();
        return true;
      },
      onButton: (type, button) => {
        flushMouseMove();
        return handleMouseEvent({ type, button, source: 'touch' });
      },
      onWheel: (deltaY, deltaX) => {
        flushMouseMove();
        handleMouseEvent({ type: 'wheel', deltaY, deltaX });
      },
      onResetButtons: () => {
        // A touch sequence only owns its own buttons; holds from the on-screen controls survive.
        releaseButtonSource('touch');
      },
      onZoomScrollStateChange: (active) => {
        setIsZoomScrollMode(active);
      }
    });

    function handlePointerLockChange() {
      const wasLocked = isLockedRef.current;
      const isLocked = document.pointerLockElement === screen;
      isLockedRef.current = isLocked;
      pendingRawLock = false;

      if (!wasLocked && isLocked) {
        clearPendingMove();
        lockAcquiredAt = performance.now();
      } else if (wasLocked && !isLocked) {
        lockAcquiredAt = 0;
        releaseMouse();
      }
    }

    function handlePointerLockError() {
      if (!pendingRawLock) return;
      pendingRawLock = false;
      if (supportsUnadjustedMovement) {
        supportsUnadjustedMovement = false;
        requestStandardPointerLock(screen);
      }
    }

    function handleWindowBlur() {
      releaseMouseAndExitPointerLock();
    }

    function handleVisibilityChange() {
      if (document.hidden) {
        releaseMouseAndExitPointerLock();
      }
    }

    function releaseMouse(force = false) {
      flushMouseMove();
      const mouse = mouseRef.current;
      const hadPressedButtons = mouse.hasPressedButtons;
      const report = mouse.reset();
      lastScrollTimeRef.current = 0;
      touchController.cancel(true);

      if (hadPressedButtons || force) {
        sendMouseRelease('relative', report);
      }
      notifyMouseButtonsReleased();
    }

    function releaseButtonSource(source: MouseButtonSource) {
      flushMouseMove();
      const mouse = mouseRef.current;
      if (!mouse.releaseSource(source)) return;
      if (!sendMouseReport('relative', mouse.buildButtonReport())) {
        releaseMouse(true);
      }
    }

    function releaseMouseAndExitPointerLock() {
      releaseMouse();

      if (document.pointerLockElement === screen) {
        document.exitPointerLock();
      }

      isLockedRef.current = false;
    }

    screen.addEventListener('click', handleMouseClick);
    screen.addEventListener('mousedown', handleMouseDown);
    screen.addEventListener('mouseup', handleMouseUp);
    screen.addEventListener('mousemove', handleMouseMove);
    screen.addEventListener('wheel', handleMouseWheel, { passive: false });
    screen.addEventListener('contextmenu', handleContextMenu);
    document.addEventListener('pointerlockchange', handlePointerLockChange);
    document.addEventListener('pointerlockerror', handlePointerLockError);
    window.addEventListener('blur', handleWindowBlur);
    document.addEventListener('visibilitychange', handleVisibilityChange);

    const detachTouch = touchController.attach(touchSurface);
    const stopTrackingTouch = trackTouchActivity();
    const unregisterMouseReleaseHandler = registerMouseReleaseHandler(releaseMouseAndExitPointerLock);
    const unregisterButtonHandler = registerMouseButtonHandler((type, button) => {
      flushMouseMove();
      handleMouseEvent({ type, button, source: 'controls' });
    });

    return () => {
      clearPendingMove();
      setIsZoomScrollMode(false);

      releaseMouseAndExitPointerLock();
      detachTouch();
      stopTrackingTouch();
      unregisterMouseReleaseHandler();
      unregisterButtonHandler();

      screen.removeEventListener('click', handleMouseClick);
      screen.removeEventListener('mousemove', handleMouseMove);
      screen.removeEventListener('mousedown', handleMouseDown);
      screen.removeEventListener('mouseup', handleMouseUp);
      screen.removeEventListener('wheel', handleMouseWheel);
      screen.removeEventListener('contextmenu', handleContextMenu);
      document.removeEventListener('pointerlockchange', handlePointerLockChange);
      document.removeEventListener('pointerlockerror', handlePointerLockError);
      window.removeEventListener('blur', handleWindowBlur);
      document.removeEventListener('visibilitychange', handleVisibilityChange);
    };
  }, [setIsZoomScrollMode, store, videoMode]);

  function disableEvent(event: Event) {
    event.preventDefault();
    event.stopPropagation();
  }

  return <>{contextHolder}</>;
};

export const RELATIVE_FLUSH_INTERVAL_MS = 8;
export const LOCK_SPIKE_WINDOW_MS = 100;
export const LOCK_SPIKE_THRESHOLD = 250;
export const STEADY_SPIKE_THRESHOLD = 800;

/**
 * Filters browser pointer-lock warp-to-center jumps right after lock acquisition
 * and anomalous X11/Wayland/high-polling-rate delta spikes.
 */
export function isAnomalousRelativeDelta(dx: number, dy: number, msSinceLock: number): boolean {
  if (!Number.isFinite(dx) || !Number.isFinite(dy)) {
    return true;
  }

  if (
    msSinceLock >= 0 &&
    msSinceLock < LOCK_SPIKE_WINDOW_MS &&
    (Math.abs(dx) > LOCK_SPIKE_THRESHOLD || Math.abs(dy) > LOCK_SPIKE_THRESHOLD)
  ) {
    return true;
  }

  return Math.abs(dx) > STEADY_SPIKE_THRESHOLD || Math.abs(dy) > STEADY_SPIKE_THRESHOLD;
}

/**
 * Splits large HID relative deltas into proportional ±maxStep chunks so fast
 * flicks preserve both total distance and diagonal direction.
 */
export function splitRelativeDelta(
  dx: number,
  dy: number,
  maxStep = 127
): Array<{ dx: number; dy: number }> {
  let remX = Math.trunc(dx);
  let remY = Math.trunc(dy);

  if (remX === 0 && remY === 0) {
    return [];
  }

  const steps = Math.ceil(Math.max(Math.abs(remX), Math.abs(remY)) / maxStep);
  if (steps <= 1) {
    return [{ dx: remX === 0 ? 0 : remX, dy: remY === 0 ? 0 : remY }];
  }

  const chunks: Array<{ dx: number; dy: number }> = [];
  for (let remaining = steps; remaining >= 1; remaining--) {
    const rawStepX = Math.max(-maxStep, Math.min(maxStep, Math.round(remX / remaining)));
    const rawStepY = Math.max(-maxStep, Math.min(maxStep, Math.round(remY / remaining)));
    const stepX = rawStepX === 0 ? 0 : rawStepX;
    const stepY = rawStepY === 0 ? 0 : rawStepY;
    chunks.push({ dx: stepX, dy: stepY });
    remX -= stepX;
    remY -= stepY;
  }

  return chunks;
}

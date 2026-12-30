import { own } from "../own.ts";
import type { JobMove } from "../api/types.ts";

/** A move's phase in plain words. A phase the browser does not know is shown as it is. */
export function movePhaseLabel(phase: string, move: Pick<JobMove, "to"> | null | undefined) {
  const to = move?.to ?? "the new host";
  const labels: Record<string, string> = {
    check: "Checking",
    build: `Building on ${to}`,
    stop: "Stopping",
    copy: "Copying",
    start: `Starting on ${to}`,
    switch: "Switching",
    release: "Cleaning up",
    undo: "Undoing",
  };
  return own(labels, phase) ?? phase;
}

/** A move can be cancelled until it switches hosts. */
export function canCancelMove(phase: string) {
  return ["", "check", "build", "stop", "copy", "start"].includes(phase);
}

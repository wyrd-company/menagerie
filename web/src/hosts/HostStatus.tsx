import type { Host, Takeover } from "../api/types.ts";
import { StatusBadge } from "../ui/StatusBadge.tsx";

export function hostCanWork(host: Host) {
  return host.connected && host.takeover?.state !== "waiting";
}

export function TakeoverStatus({ takeover }: { takeover: Takeover | null }) {
  return takeover?.state === "waiting" ? (
    <StatusBadge state="host-update" label="Waiting to join" />
  ) : null;
}

export function HostStatus({ host }: { host: Pick<Host, "connected" | "updateNeeded"> }) {
  if (host.updateNeeded) return <StatusBadge state="host-update" label="Needs an update" />;
  if (host.connected) return <StatusBadge state="running" label="Connected" />;
  return <StatusBadge state="stopped" label="Away" />;
}

export function ReportTime({ at }: { at: string | null }) {
  return at ? (
    <time dateTime={at}>
      {new Date(at).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}
    </time>
  ) : (
    "No report yet"
  );
}

export function freeSpace(bytes: number | null) {
  if (bytes === null) return "—";
  const sizes = [
    ["TB", 1e12],
    ["GB", 1e9],
    ["MB", 1e6],
    ["kB", 1e3],
  ] as const;
  const [unit, divisor] = sizes.find(([, size]) => bytes >= size) ?? ["B", 1];
  return `${new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 }).format(bytes / divisor)} ${unit}`;
}

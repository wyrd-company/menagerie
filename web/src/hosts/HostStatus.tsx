import type { Host } from "../api/types.ts";
import { StatusBadge } from "../ui/StatusBadge.tsx";

export function HostStatus({ host }: { host: Pick<Host, "connected" | "updateNeeded"> }) {
  if (host.updateNeeded) return <StatusBadge state="host-update" label="Needs an update" />;
  if (host.connected) return <StatusBadge state="running" label="Connected" />;
  return <StatusBadge state="stopped" label="Away" />;
}

export function ReportTime({ at }: { at: string | null }) {
  return at ? <time dateTime={at}>{new Date(at).toLocaleString()}</time> : "No report yet";
}

export function freeSpace(bytes: number | null) {
  if (bytes === null) return "—";
  const [unit, divisor] = bytes >= 1e12 ? (["TB", 1e12] as const) : (["GB", 1e9] as const);
  return `${new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 }).format(bytes / divisor)} ${unit}`;
}

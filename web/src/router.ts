import { useSyncExternalStore } from "react";

// The page routes: the workspace list, create, a workspace's upgrade, answers and move, the
// registered templates and backup repositories, and the policy settings.
export type Route =
  | { screen: "list"; jobId: string | null; host: string | null }
  | { screen: "policies" }
  | { screen: "hosts" }
  | { screen: "templates" }
  | { screen: "backups" }
  | { screen: "create"; jobId: string | null; host: string | null }
  | { screen: "upgrade" | "answers" | "move"; workspace: string; jobId: string | null }
  | { screen: "missing"; path: string };

export function parseRoute(pathname: string, search: string): Route {
  if (pathname === "/hosts") return { screen: "hosts" };
  if (pathname === "/policies") return { screen: "policies" };
  if (pathname === "/templates") return { screen: "templates" };
  if (pathname === "/backup-repositories") return { screen: "backups" };
  const query = new URLSearchParams(search);
  const jobId = query.get("job");
  const host = query.get("host");
  if (pathname === "/" || pathname === "") return { screen: "list", jobId, host };
  if (pathname === "/create") return { screen: "create", jobId, host };
  const own = /^\/workspaces\/([^/]+)\/(upgrade|answers|move)\/?$/.exec(pathname);
  if (own?.[1]) {
    const screen = own[2] as "upgrade" | "answers" | "move";
    try {
      return { screen, workspace: decodeURIComponent(own[1]), jobId };
    } catch {
      return { screen: "missing", path: pathname };
    }
  }
  return { screen: "missing", path: pathname };
}

function jobAndHost(path: string, jobId?: string, host?: string) {
  const query = new URLSearchParams();
  if (jobId) query.set("job", jobId);
  if (host) query.set("host", host);
  return query.size ? `${path}?${query}` : path;
}

export const paths = {
  hosts: () => "/hosts",
  policies: () => "/policies",
  templates: () => "/templates",
  backups: () => "/backup-repositories",
  list: (jobId?: string, host?: string) => jobAndHost("/", jobId, host),
  create: (jobId?: string, host?: string) => jobAndHost("/create", jobId, host),
  upgrade: (workspace: string, jobId?: string) =>
    `/workspaces/${encodeURIComponent(workspace)}/upgrade${jobId ? `?job=${encodeURIComponent(jobId)}` : ""}`,
  answers: (workspace: string, jobId?: string) =>
    jobAndHost(`/workspaces/${encodeURIComponent(workspace)}/answers`, jobId),
  move: (workspace: string, jobId?: string) =>
    jobAndHost(`/workspaces/${encodeURIComponent(workspace)}/move`, jobId),
};

const listeners = new Set<() => void>();
function subscribe(listener: () => void) {
  listeners.add(listener);
  window.addEventListener("popstate", listener);
  return () => {
    listeners.delete(listener);
    window.removeEventListener("popstate", listener);
  };
}
const snapshot = () => window.location.pathname + window.location.search;

export function navigate(to: string, options: { replace?: boolean } = {}) {
  if (options.replace) window.history.replaceState(null, "", to);
  else window.history.pushState(null, "", to);
  for (const listener of listeners) listener();
  if (!options.replace) window.scrollTo({ top: 0 });
}

export function useRoute(): Route {
  const location = useSyncExternalStore(subscribe, snapshot);
  const url = new URL(location, "http://local");
  return parseRoute(url.pathname, url.search);
}

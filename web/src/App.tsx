import { useEffect, useState } from "react";
import { getVersion } from "./api/client.ts";
import { paths, useRoute } from "./router.ts";
import { CreateWorkspace } from "./screens/CreateWorkspace.tsx";
import { ChangeAnswers } from "./screens/ChangeAnswers.tsx";
import { MoveWorkspace } from "./screens/MoveWorkspace.tsx";
import { UpgradeWorkspace } from "./screens/UpgradeWorkspace.tsx";
import { PoliciesScreen } from "./screens/Policies.tsx";
import { TemplatesScreen } from "./screens/Templates.tsx";
import { BackupRepositoriesScreen } from "./screens/BackupRepositories.tsx";
import { HostsScreen } from "./screens/Hosts.tsx";
import { useHosts } from "./hosts/useHosts.ts";
import { WorkspaceList } from "./screens/WorkspaceList.tsx";
import mark from "./brand/mark.svg";
import { Link } from "./ui/Link.tsx";

const titles = {
  list: "Workspaces",
  hosts: "Hosts",
  policies: "Policies",
  templates: "Templates",
  backups: "Backup repositories",
  create: "New workspace",
  upgrade: "Upgrade",
  answers: "Change answers",
  move: "Move",
  missing: "Not found",
};

export const REPORT_ISSUE_URL = "https://github.com/wyrd-company/menagerie/issues/new";

export function App() {
  const route = useRoute();
  const hosts = useHosts(route.screen);
  const waiting = hosts.data?.pending.length ?? 0;
  const [version, setVersion] = useState<string | null>(null);

  useEffect(() => {
    getVersion().then(setVersion, () => undefined);
  }, []);

  useEffect(() => {
    const name =
      "workspace" in route ? `${titles[route.screen]} ${route.workspace}` : titles[route.screen];
    document.title = `${name} · Menagerie`;
  }, [route]);

  return (
    <div className="shell">
      <a className="skip" href="#main">
        Skip to content
      </a>
      <header className="masthead">
        <Link href={paths.list()} className="wordmark" aria-label="Menagerie, workspace list">
          <img className="wordmark-mark" src={mark} alt="" width="28" height="28" />
          <span className="wordmark-name">Menagerie</span>
        </Link>
        <nav aria-label="Main">
          <Link href={paths.list()} aria-current={route.screen === "list" ? "page" : undefined}>
            Workspaces
          </Link>
          <Link href={paths.create()} aria-current={route.screen === "create" ? "page" : undefined}>
            New workspace
          </Link>
          <Link
            href={paths.templates()}
            aria-current={route.screen === "templates" ? "page" : undefined}
          >
            Templates
          </Link>
          <Link
            href={paths.backups()}
            aria-current={route.screen === "backups" ? "page" : undefined}
          >
            Backups
          </Link>
          <Link
            href={paths.policies()}
            aria-current={route.screen === "policies" ? "page" : undefined}
          >
            Policies
          </Link>
          <Link href={paths.hosts()} aria-current={route.screen === "hosts" ? "page" : undefined}>
            Hosts
            {waiting ? (
              <span className="host-nav-count">
                {waiting}
                <span className="sr-only"> waiting for approval</span>
              </span>
            ) : null}
          </Link>
        </nav>
        <form method="post" action="/auth/logout" className="signout">
          <button type="submit" className="ghost">
            Sign out
          </button>
        </form>
      </header>
      <main id="main" tabIndex={-1}>
        {route.screen === "hosts" ? <HostsScreen {...hosts} /> : null}
        {route.screen === "policies" ? <PoliciesScreen hosts={hosts.data?.hosts} /> : null}
        {route.screen === "templates" ? <TemplatesScreen /> : null}
        {route.screen === "backups" ? <BackupRepositoriesScreen /> : null}
        {route.screen === "list" ? (
          <WorkspaceList jobId={route.jobId} hostFilter={route.host} hosts={hosts} />
        ) : null}
        {route.screen === "create" ? (
          <CreateWorkspace jobId={route.jobId} requestedHost={route.host} hosts={hosts} />
        ) : null}
        {route.screen === "upgrade" ? (
          <UpgradeWorkspace key={route.workspace} workspace={route.workspace} jobId={route.jobId} />
        ) : null}
        {route.screen === "answers" ? (
          <ChangeAnswers key={route.workspace} workspace={route.workspace} jobId={route.jobId} />
        ) : null}
        {route.screen === "move" ? (
          <MoveWorkspace
            key={route.workspace}
            workspace={route.workspace}
            jobId={route.jobId}
            hosts={hosts}
          />
        ) : null}
        {route.screen === "missing" ? (
          <section className="screen">
            <h1>Not found</h1>
            <p>
              Nothing lives at <span className="mono">{route.path}</span>.{" "}
              <Link href={paths.list()}>Go to the workspace list</Link>.
            </p>
          </section>
        ) : null}
      </main>
      <footer className="shell-footer">
        <a href={REPORT_ISSUE_URL} target="_blank" rel="noopener noreferrer">
          Report an issue
        </a>
        {version ? <span className="muted">Menagerie {version}</span> : null}
      </footer>
    </div>
  );
}

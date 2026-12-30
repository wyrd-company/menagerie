import { render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Workspace } from "../api/types.ts";
import { WorkspaceList } from "../screens/WorkspaceList.tsx";
import { JobConsole } from "./JobConsole.tsx";
import { initialJobView } from "./jobView.ts";

const job = {
  jobId: "j1",
  host: "local",
  workspace: "sample",
  operation: "commit",
  state: "running",
  phase: "backup",
  createdAt: "2026-01-01T00:00:00Z",
  finishedAt: null,
  lastEventId: 1,
  error: null,
  deadline: null,
  limit: null,
  move: null,
};

afterEach(() => vi.unstubAllGlobals());

describe("a commit job", () => {
  it("is named in the console", () => {
    render(<JobConsole view={{ ...initialJobView, job }} onReconnect={() => {}} />);
    expect(screen.getByRole("heading", { name: /^Commit sample$/ })).toBeInTheDocument();
  });

  it("explains when another host kept a workspace name", () => {
    render(
      <JobConsole
        view={{
          ...initialJobView,
          state: "failed",
          job: {
            ...job,
            state: "failed",
            error: { kind: "name-taken", message: "takeover result" },
          },
        }}
        onReconnect={() => {}}
      />,
    );
    expect(screen.getByText(/another host has a workspace with that name/i)).toBeVisible();
    expect(screen.queryByText("name-taken")).not.toBeInTheDocument();
  });

  it("is named on its workspace's row", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (path: string) =>
        Response.json(
          path === "/api/jobs"
            ? { jobs: [job] }
            : {
                workspaces: [
                  {
                    policies: [],
                    needsChoice: [],
                    selectionRevision: 0,
                    appliedRevision: 0,
                    applyFailure: null,
                    selectionImported: true,
                    xolotlKey: null,
                    template: null,
                    backupRepository: null,
                    appliedVersion: null,
                    host: { name: "local", connected: true, reportedAt: null },
                    appliedCommit: null,
                    needsUpgrade: false,
                    copies: [],
                    name: "sample",
                    state: "running",
                    containerId: "c1",
                    activeJob: { jobId: "j1", operation: "commit", state: "running" },
                  },
                ] satisfies Workspace[],
              },
        ),
      ),
    );
    render(
      <WorkspaceList
        jobId={null}
        hostFilter={null}
        hosts={{ data: null, error: null, refresh: async () => {} }}
      />,
    );
    expect(await screen.findByText(/committing · running/)).toBeInTheDocument();
  });
});

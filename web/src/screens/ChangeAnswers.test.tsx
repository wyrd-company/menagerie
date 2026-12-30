import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ChangeAnswers } from "./ChangeAnswers.tsx";

function stubApi(workspace: object) {
  const started: unknown[] = [];
  vi.stubGlobal("fetch", async (path: string, init?: RequestInit) => {
    if (path === "/api/jobs" && init?.method === "POST") {
      started.push(JSON.parse(init.body as string));
      return Response.json({ jobId: "job-1", workspace: "sample" }, { status: 202 });
    }
    if (path === "/api/workspaces")
      return Response.json({
        workspaces: [
          {
            name: "sample",
            template: { id: "sample-kit", name: "Sample kit" },
            appliedVersion: "1.0.0",
            needsUpgrade: true,
            copies: [],
            activeJob: null,
            ...workspace,
          },
        ],
      });
    return Response.json({}, { status: 404 });
  });
  return started;
}

afterEach(() => {
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

describe("changing answers", () => {
  it("starts at the version the workspace has, also when a newer one exists", async () => {
    const started = stubApi({});
    render(<ChangeAnswers workspace="sample" jobId={null} />);
    expect(await screen.findByText("Sample kit 1.0.0")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Begin interview" }));
    await waitFor(() => expect(window.location.search).toBe("?job=job-1"));
    expect(window.location.pathname).toBe("/workspaces/sample/answers");
    expect(started).toEqual([{ operation: "change-answers", workspace: "sample" }]);
  });

  it.each([
    ["an unregistered template", { template: null }, /Register this workspace's template/],
    [
      "an unknown version",
      { appliedVersion: null },
      /template version of this workspace is unknown/,
    ],
  ])("refuses %s", async (_, workspace, message) => {
    stubApi(workspace);
    render(<ChangeAnswers workspace="sample" jobId={null} />);
    expect(await screen.findByRole("alert")).toHaveTextContent(message);
    expect(screen.getByRole("button", { name: "Begin interview" })).toBeDisabled();
  });
});

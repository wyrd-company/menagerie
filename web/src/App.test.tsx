import { cleanup, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { App, REPORT_ISSUE_URL } from "./App.tsx";

describe("App shell", () => {
  beforeEach(() => {
    window.history.replaceState(null, "", "/unknown-route");
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      new Response(JSON.stringify({ hosts: [], pending: [], controllerHostKey: "" }), {
        status: 200,
      }),
    );
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  test("renders a footer link to report an issue on GitHub", () => {
    render(<App />);
    const footer = screen.getByRole("contentinfo");
    const link = within(footer).getByRole("link", { name: "Report an issue" });
    expect(link).toHaveAttribute("href", REPORT_ISSUE_URL);
    expect(link).toHaveAttribute("target", "_blank");
    expect(link).toHaveAttribute("rel", "noopener noreferrer");
  });
});

import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, test, vi } from "vitest";
import type { Hosts } from "../api/types.ts";
import { HostsScreen } from "./Hosts.tsx";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const data: Hosts = {
  controllerHostKey: "SHA256:controller-key",
  hosts: [],
  pending: [
    { name: "build", fingerprint: "SHA256:agent/key", address: "192.0.2.5", replaces: true },
    { name: "build", fingerprint: "SHA256:another/key", address: "192.0.2.6", replaces: true },
  ],
};

test("shows which key replaces a host and approves the fingerprint on the chosen row", async () => {
  const user = userEvent.setup();
  const call = vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(null, { status: 204 }));
  const refresh = vi.fn(async () => {});
  render(<HostsScreen data={data} error={null} refresh={refresh} />);

  const entries = screen.getAllByRole("listitem", { name: "build" });
  const row = within(entries[0]!);
  expect(row.getByText("SHA256:agent/key")).toBeVisible();
  expect(row.getByText(/compare this fingerprint/i)).toBeVisible();
  expect(row.getByText(/replaces the key for build/i)).toBeVisible();
  await user.click(row.getByRole("button", { name: "Approve host" }));
  expect(call).toHaveBeenCalledWith(
    "/api/hosts/build/approvals",
    expect.objectContaining({ method: "POST", body: '{"fingerprint":"SHA256:agent/key"}' }),
  );
  expect(refresh).toHaveBeenCalledOnce();
});

test("copies the controller host key and a valid host name into the configuration", async () => {
  const user = userEvent.setup();
  render(<HostsScreen data={data} error={null} refresh={async () => {}} />);

  await user.click(screen.getByRole("button", { name: "Add a host" }));
  await user.type(screen.getByLabelText("Host name (optional)"), "sample-01");
  await user.click(screen.getByRole("button", { name: "Copy configuration" }));
  expect(await navigator.clipboard.readText()).toBe(
    'controller:\n  address: ssh://controller.example:8022\n  host-key: "SHA256:controller-key"\n  name: "sample-01"',
  );
  expect(screen.getByRole("status")).toHaveTextContent("Copied");
});

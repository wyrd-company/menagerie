import { describe, expect, it } from "vitest";
import { parseRoute, paths } from "./router.ts";

describe("the move page's route", () => {
  it.each(["sample", "sample space", "équipe-données", "100%", "a?b#c"])(
    "goes to the workspace %j and back",
    (name) => {
      const url = new URL(paths.move(name, "job 1"), "http://local");
      expect(url.pathname).toBe(`/workspaces/${encodeURIComponent(name)}/move`);
      expect(parseRoute(url.pathname, url.search)).toEqual({
        screen: "move",
        workspace: name,
        jobId: "job 1",
      });
    },
  );

  it("is not found for a name that does not decode", () => {
    expect(parseRoute("/workspaces/%E0%A4%A/move", "")).toMatchObject({ screen: "missing" });
  });
});

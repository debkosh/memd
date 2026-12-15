import assert from "node:assert/strict";
import test from "node:test";
import { agents, withoutToken } from "./agentSetup.ts";

const url = "https://memd.example.com/mcp/s3cr3t-token";

test("every agent's setup carries the address, and the shown one no token", () => {
  for (const agent of agents) {
    assert.ok(agent.text(url).includes(url), agent.name);
    assert.ok(!agent.text(withoutToken(url)).includes("s3cr3t"), agent.name);
  }
  assert.equal(withoutToken(url), "https://memd.example.com/mcp/…");
});

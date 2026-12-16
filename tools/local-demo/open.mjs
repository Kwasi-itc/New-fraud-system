// Local-only seed and acceptance tests for the open Compose project.
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { setTimeout as delay } from "node:timers/promises";

const port = Number(process.env.POSTGRES_GATEWAY_PORT || 8088);
if (!Number.isInteger(port) || port < 1 || port > 65535) throw Error("Invalid gateway port");
const origin = `http://localhost:${port}`;
const command = process.argv[2] ?? "seed";
if (!["seed", "verify"].includes(command)) throw Error("Expected seed or verify");

async function call(path, body, options = {}) {
  const { headers, status } = options;
  const response = await fetch(origin + path, {
    method: body === undefined ? "GET" : "POST",
    headers: { Origin: origin, "Content-Type": "application/json", ...headers },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(30000), redirect: "manual",
  });
  const text = await response.text();
  if (status ? !status.includes(response.status) : !response.ok) {
    throw Error(`${path} returned ${response.status} ${text.slice(0, 260)}`);
  }
  if (!text || !response.ok) return null;
  return JSON.parse(text);
}

const models = "/services/data-model/v1/tenants";
const cases = id => `/services/cases/v1/tenants/${id}`;
const directory = () => call(models).then(data => data.tenants);
async function seed(key, name) {
  let tenant = (await directory()).find(t => t.external_key === key);
  if (!tenant) tenant = (await call(models, { name, external_key: key })).tenant;
  assert.equal(tenant.name, name, "Existing tenant has a different name");
  const { id } = tenant;
  if (tenant.status !== "active") {
    await call(`${models}/${id}/provision`, {});
    for (let attempt = 0; attempt < 60; attempt++) {
      tenant = (await directory()).find(t => t.id === id);
      if (tenant?.status === "active") break;
      await delay(1000);
    }
    assert.equal(tenant?.status, "active");
  }
  const path = cases(id) + "/inboxes";
  const inbox = ((await call(path)).inboxes ?? []).find(i => i.name === "Investigation") ??
    (await call(path, { name: "Investigation" })).inbox;
  console.log(name, id);
  return { id, inbox: inbox.id };
}

const a = await seed("open_demo_north", "North Demo");
const b = await seed("open_demo_south", "South Demo");
assert.notEqual(a.id, b.id);
if (command === "verify") {
  for (const { id } of [a, b]) {
    for (const [service, path] of [
      ["data-model", "tables"], ["decisions", "scenarios"], ["ingestion", "rollups"],
      ["screening", "dataset-update-jobs"], ["cases", "cases"],
    ]) await call(`/services/${service}/v1/tenants/${id}/${path}`);
  }
  const review = await call("/services/screening/v1/private-lists/capabilities", undefined, {
    headers: { "X-Tenant-ID": a.id },
  });
  assert.equal(review.different_reviewer_required, false);
  const actor = { name: "Demo Reviewer", email: "demo@example.test", profile_picture_url: "https://example.test/avatar.png" };
  const input = { inbox_id: a.inbox, name: `Demo review ${randomUUID()}`, actor };
  const path = cases(a.id) + "/cases";
  const second = cases(b.id) + "/cases";
  const result = await Promise.all([call(path, input), call(path, { ...input, name: "Second " + input.name })]);
  const details = await Promise.all(result.map(row => call(`${path}/${row.case.id}`)));
  const [one, two] = details.map(row => row.case.contributors[0]);
  for (const [key, value] of Object.entries(actor)) assert.equal(one[key], value);
  assert.equal(one.user_id, two.user_id);
  const other = (await call(second, { ...input, inbox_id: b.inbox })).case;
  assert.notEqual((await call(`${second}/${other.id}`)).case.contributors[0].user_id, one.user_id);
  await call(`${second}/${result[0].case.id}`, undefined, { status: [404] });
  await call(second, { ...input, actor: { ...actor, email: "rollback@example.test" } }, { status: [400, 404, 409, 422] });
  await call(path, { ...input, actor: { ...actor, email: "invalid" } }, { status: [400, 422] });
  await call(path, undefined, { headers: { "X-Tenant-ID": b.id }, status: [400] });
  const anonymous = await call(path, { name: "Anonymous review", inbox_id: a.inbox });
  const anonymousDetail = await call(`${path}/${anonymous.case.id}`);
  assert.equal(anonymousDetail.case.contributors[0].name, "Anonymous");
  assert.equal(anonymousDetail.case.contributors[0].email, undefined);
  console.log("Five APIs, concurrent profiles, anonymous creation and tenant boundaries passed.");
}
console.log(`Open ${origin}/tenants`);

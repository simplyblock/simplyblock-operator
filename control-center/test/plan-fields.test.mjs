// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the New protection plan dialog writes for a guest site's storage host,
// and how a plan's automatic restart after a storage recovery is set and
// changed. The discovery is built from agent statuses shaped as dr-agent
// publishes them; the edit runs against the console's mock DR hub.
//
// Run: npm test
import {test, before, after} from "node:test";
import assert from "node:assert/strict";
import {startConsole} from "./console.mjs";

let console_, page;
before(async () => {
  console_ = await startConsole();
  page = await console_.open();
});
after(async () => { await console_.stop(); });

// riyadh-host runs storage cluster u-riyadh, which guest-1 uses; jeddah-host
// runs its own; guest-3 names a storage cluster no agent reports.
const statuses = {
  "riyadh-host": {cluster: "riyadh-host", storageClusters: [{name: "simplyblock/sb", uuid: "u-riyadh", phase: "Online"}]},
  "jeddah-host": {cluster: "jeddah-host", storageClusters: [{name: "simplyblock/sb", uuid: "u-jeddah", phase: "Online"}]},
  "guest-1": {cluster: "guest-1", storageHost: {clusterID: "u-riyadh"}},
  "guest-3": {cluster: "guest-3", storageHost: {clusterID: "u-gone"}},
};

const withDisc = (fn, ...args) => page.evaluate(([statuses, fn, args]) => {
  const clusters = Object.entries(statuses).map(([name, st]) => discoveredCluster(name, null, null, st));
  const disc = {clusters, byName: Object.fromEntries(clusters.map(c => [c.name, c]))};
  return window[fn](disc, ...args);
}, [statuses, fn, args]);

test("a plan's discovered guest site gets its storage host, a site with its own storage none", async () => {
  const sites = await withDisc("planSites", [{name: "riyadh", cluster: "guest-1"}, {name: "jeddah", cluster: "jeddah-host"}], false);
  assert.deepEqual(sites.map(s => [s.name, s.cluster, s.storageHost || ""]), [["riyadh", "guest-1", "riyadh-host"], ["jeddah", "jeddah-host", ""]]);
});

test("a plan's sites typed by hand keep the storage host typed", async () => {
  const sites = await withDisc("planSites", [{name: "riyadh", cluster: "guest-9", storageHost: "riyadh-host"}, {name: "jeddah", cluster: "jeddah-host", storageHost: ""}], true);
  assert.deepEqual(sites.map(s => [s.cluster, s.storageHost || ""]), [["guest-9", "riyadh-host"], ["jeddah-host", ""]]);
});

test("a plan's storage line places every site", async () => {
  const r = await withDisc("planStorage", [{name: "riyadh", cluster: "guest-1", storageHost: "riyadh-host"}, {name: "jeddah", cluster: "jeddah-host"}], false);
  assert.equal(r.blocking, "");
  assert.equal(r.guests, true);
  assert.deepEqual(r.rows.map(x => [x.site, x.host, x.state]), [["riyadh", "riyadh-host", "ok"], ["jeddah", "jeddah-host", "ok"]]);
});

test("a discovered site whose storage host cannot be found blocks the plan, with the reason", async () => {
  const r = await withDisc("planStorage", [{name: "a", cluster: "guest-3"}, {name: "b", cluster: "jeddah-host"}], false);
  assert.match(r.blocking, /u-gone/);
});

test("a host typed by hand that disagrees with the one found is shown, not blocking", async () => {
  const r = await withDisc("planStorage", [{name: "a", cluster: "guest-1", storageHost: "jeddah-host"}, {name: "b", cluster: "jeddah-host"}], true);
  assert.equal(r.blocking, "");
  assert.equal(r.rows[0].state, "mismatch");
  assert.match(r.rows[0].message, /riyadh-host/);
});

test("automatic restart is written only when turned on, with the stable time when one is given", async () => {
  const spec = v => page.evaluate(v => autoRestartSpec(v), v);
  assert.equal(await spec({autoRestart: false}), null);
  assert.deepEqual(await spec({autoRestart: true, stableFor: ""}), {enabled: true});
  assert.deepEqual(await spec({autoRestart: true, stableFor: " 5m "}), {enabled: true, stableFor: "5m"});
});

test("the stable time is a duration", async () => {
  const err = x => page.evaluate(x => stableForError(x), x);
  for (const ok of ["", "90s", "2m", "1h30m"]) assert.equal(await err(ok), null, ok);
  for (const bad of ["2", "two minutes", "-1m", "1d"]) assert.ok(await err(bad), bad);
});

test("editing a plan's automatic restart turns it off and on again, keeping the stable time", async () => {
  const run = (plan, v) => page.evaluate(async ([plan, v]) => {
    const p = (await drhub.plans()).find(x => x.name === plan);
    await editAutoRestartDialog(p).run(v);
    return (await drhub.plans()).find(x => x.name === plan).autoRestart;
  }, [plan, v]);
  const plan = await page.evaluate(async () => (await drhub.plans()).find(p => p.autoRestart && p.autoRestart.enabled).name);
  assert.deepEqual(await run(plan, {autoRestart: false, stableFor: "3m"}), {enabled: false, stableFor: "3m"});
  assert.deepEqual(await run(plan, {autoRestart: true, stableFor: "4m"}), {enabled: true, stableFor: "4m"});
});

test("the edit dialog opens on the plan's current setting", async () => {
  const defs = await page.evaluate(async () => {
    const p = (await drhub.plans()).find(x => x.autoRestart && x.autoRestart.enabled);
    const f = editAutoRestartDialog(p).fields({});
    return Object.fromEntries(f.filter(x => x.k).map(x => [x.k, x.def]));
  });
  assert.equal(defs.autoRestart, true);
  assert.match(defs.stableFor, /^[0-9]+[smh]$/);
});

// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Where a cluster's storage lives, as the console works it out from what the
// DR hub's agents report. A guest cluster runs only the CSI driver: its volumes
// live on a storage host, the cluster that reports the storage cluster the
// guest's CSI credentials, or failing those its StorageClasses, name. A cluster
// that runs a storage cluster of its own is its own host. The discovery is
// built from agent statuses shaped as dr-agent publishes them, so the test
// needs no cluster.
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

// Riyadh's host runs storage cluster u-riyadh with pools guest-1 and guest-2;
// Jeddah's runs u-jeddah. guest-1 has CSI credentials naming u-riyadh,
// guest-2 has none but a StorageClass on u-riyadh, guest-3 names a storage
// cluster no agent reports, and guest-4 reports neither.
const statuses = {
  "riyadh-host": {cluster: "riyadh-host", storageClusters: [{name: "simplyblock/sb", uuid: "u-riyadh", phase: "Online",
    pools: [{name: "guest-1"}, {name: "guest-2"}]}]},
  "jeddah-host": {cluster: "jeddah-host", storageClusters: [{name: "simplyblock/sb", uuid: "u-jeddah", phase: "Online"}]},
  "guest-1": {cluster: "guest-1", storageHost: {clusterID: "u-riyadh", endpoint: "https://riyadh:8080"}},
  "guest-2": {cluster: "guest-2", inventory: {storageClasses: [
    {name: "simplyblock-dr", driver: "csi.simplyblock.io", clusterID: "u-riyadh", pool: "guest-2"},
    {name: "local-path", driver: "rancher.io/local-path"}]}},
  "guest-3": {cluster: "guest-3", storageHost: {clusterID: "u-gone"}},
  "guest-4": {cluster: "guest-4"},
};

const hostOf = cluster => page.evaluate(([statuses, cluster]) => {
  const clusters = Object.entries(statuses).map(([name, st]) => discoveredCluster(name, null, null, st));
  const disc = {clusters, byName: Object.fromEntries(clusters.map(c => [c.name, c]))};
  return storageHostOf(disc, cluster);
}, [statuses, cluster]);

test("a guest's CSI credentials place it on the host that runs that storage cluster", async () => {
  const r = await hostOf("guest-1");
  assert.equal(r.host, "riyadh-host");
  assert.equal(r.clusterID, "u-riyadh");
  assert.equal(r.own, false);
});

test("without CSI credentials, a guest's simplyblock StorageClass places it", async () => {
  const r = await hostOf("guest-2");
  assert.equal(r.host, "riyadh-host");
  assert.equal(r.clusterID, "u-riyadh");
});

test("a cluster that runs its own storage cluster is its own host", async () => {
  const r = await hostOf("jeddah-host");
  assert.equal(r.own, true);
  assert.equal(r.host, "jeddah-host");
});

test("a storage cluster no agent reports leaves the host unknown, and says which", async () => {
  const r = await hostOf("guest-3");
  assert.equal(r.host, "");
  assert.match(r.reason, /u-gone/);
});

test("a cluster that names no storage cluster says so", async () => {
  const r = await hostOf("guest-4");
  assert.equal(r.host, "");
  assert.match(r.reason, /guest-4/);
});

test("a cluster the hub does not know says so", async () => {
  const r = await hostOf("nowhere");
  assert.equal(r.host, "");
  assert.match(r.reason, /nowhere/);
});

// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Connecting a cluster to the active DR stack: the console builds the
// documented dr-simplyblock-spoke install command from the cluster's name, the
// stack's API server, a join token, and the stack's CA, checks the name and
// the address before minting a token, and follows the cluster until it is
// registered, its dr-agent reports, and its storage is placed.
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

const call = (fn, ...args) => page.evaluate(([fn, args]) => window[fn](...args), [fn, args]);

test("the join command installs the spoke chart with the cluster's name, the stack's address, the token, and the CA", async () => {
  const cmd = await call("joinCommand", {cluster: "guest-1", apiserver: "https://riyadh-dr.example.com:6443", token: "tok", caData: "Q0E="});
  assert.match(cmd, /^helm install dr-simplyblock-spoke simplyblock\/dr-simplyblock-spoke/);
  assert.match(cmd, /--namespace dr-simplyblock --create-namespace/);
  assert.match(cmd, /--set clusterName=guest-1/);
  assert.match(cmd, /--set hub\.apiserver=https:\/\/riyadh-dr\.example\.com:6443/);
  assert.match(cmd, /--set hub\.token='tok'/);
  assert.match(cmd, /--set hub\.caData='Q0E='/);
  // a simplyblock cluster already runs the snapshotter and csi-addons
  assert.match(cmd, /--set 'stackOmit=\{snapshotter,csi-addons-crds,csi-addons-controller\}'/);
});

test("a publicly trusted stack certificate joins without a CA", async () => {
  const cmd = await call("joinCommand", {cluster: "guest-1", apiserver: "https://dr.example.com", token: "tok", caData: ""});
  assert.doesNotMatch(cmd, /hub\.caData/);
  assert.match(cmd, /--set hub\.publiclyTrustedCA=true/);
});

test("the cluster name is a DNS label not taken by a managed cluster", async () => {
  const taken = ["guest-1", "riyadh-host"];
  assert.equal(await call("joinNameError", "guest-2", taken), null);
  assert.match(await call("joinNameError", "Guest_2", taken), /DNS label/);
  assert.match(await call("joinNameError", "guest-1", taken), /already/);
});

test("the stack's address is an https URL", async () => {
  assert.equal(await call("joinServerError", "https://riyadh-dr.example.com:6443"), null);
  assert.match(await call("joinServerError", "riyadh-dr.example.com"), /https/);
  assert.match(await call("joinServerError", "http://riyadh-dr.example.com"), /https/);
});

test("a cluster's progress: registered, agent reporting, storage placed", async () => {
  const progress = (mc, st, statuses) => page.evaluate(([mc, st, statuses]) => {
    const clusters = Object.entries(statuses).map(([n, s]) => discoveredCluster(n, n === "guest-1" ? mc : null, null, s));
    const disc = {clusters, byName: Object.fromEntries(clusters.map(c => [c.name, c]))};
    return joinProgress(disc, "guest-1");
  }, [mc, st, statuses]);
  const available = {status: {conditions: [{type: "ManagedClusterConditionAvailable", status: "True"}]}};
  const host = {"riyadh-host": {storageClusters: [{name: "simplyblock/sb", uuid: "u-r"}]}};

  let r = await progress(null, null, {});
  assert.deepEqual([r.registered, r.reporting, r.storage], [false, false, ""]);

  r = await progress(available, null, Object.assign({"guest-1": null}, host));
  assert.deepEqual([r.registered, r.reporting], [true, false]);

  r = await progress(available, null, Object.assign({"guest-1": {storageHost: {clusterID: "u-r"}}}, host));
  assert.deepEqual([r.registered, r.reporting, r.storage, r.done], [true, true, "riyadh-host", true]);
});

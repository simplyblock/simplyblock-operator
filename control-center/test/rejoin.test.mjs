// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Re-joining clusters after a takeover: the DR stack that took over lists
// the clusters its plans name that are not registered with it, and gives the
// commands that point each one's klusterlet at it, as dr-hub activate
// -join-kubeconfig does: a new bootstrap kubeconfig, and the credential for
// the old stack deleted so the cluster registers again under its name.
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

test("the re-join commands point the klusterlet at this stack and drop the old credential", async () => {
  const cmd = await page.evaluate(() => rejoinCommands({apiserver: "https://jeddah-dr.example.com:6443", token: "tok", caData: "Q0E="}));
  assert.match(cmd, /kubectl apply -f - <<'EOF'/);
  assert.match(cmd, /name: bootstrap-hub-kubeconfig\n\s+namespace: open-cluster-management-agent/);
  assert.match(cmd, /server: https:\/\/jeddah-dr\.example\.com:6443/);
  assert.match(cmd, /certificate-authority-data: Q0E=/);
  assert.match(cmd, /token: tok/);
  assert.match(cmd, /kubectl -n open-cluster-management-agent delete secret hub-kubeconfig-secret --ignore-not-found/);
});

test("without a CA the kubeconfig trusts the system roots", async () => {
  const cmd = await page.evaluate(() => rejoinCommands({apiserver: "https://dr.example.com", token: "tok", caData: ""}));
  assert.doesNotMatch(cmd, /certificate-authority-data/);
});

test("the clusters to re-join are those the plans name that this stack does not have available", async () => {
  const r = await page.evaluate(() => {
    const mc = ok => ({status: {conditions: [{type: "ManagedClusterConditionAvailable", status: ok ? "True" : "False"}]}});
    const clusters = [
      discoveredCluster("jeddah-host", mc(true), null, {}),
      discoveredCluster("guest-3", mc(true), null, {}),
      discoveredCluster("riyadh-host", mc(false), null, null),
    ];
    const disc = {clusters, byName: Object.fromEntries(clusters.map(c => [c.name, c]))};
    const plans = [{name: "riyadh-jeddah", sync: false, sites: [
      {name: "riyadh", cluster: "guest-1", storageHost: "riyadh-host"},
      {name: "jeddah", cluster: "guest-3", storageHost: "jeddah-host"}]}];
    return rejoinCandidates(disc, plans);
  });
  // guest-1 is unknown to this stack, riyadh-host registered but unavailable
  assert.deepEqual(r.map(x => [x.cluster, x.plans]), [["guest-1", ["riyadh-jeddah"]], ["riyadh-host", ["riyadh-jeddah"]]]);
});

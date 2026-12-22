// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Console mode. "full" is the storage control plane console with a DR section;
// "dr" is the stripped-down DR console deployed next to dr-hub on a hub that
// has no simplyblock control plane: only the DR section exists, nothing reads
// the storage CRDs or the operator API.
const DR_ONLY = (window.SB_CONFIG || {}).mode === "dr"
  // design preview only: ?mode=dr on the fixture backend shows the DR-only console
  || (!!(window.SB_CONFIG || {}).mock && new URLSearchParams(location.search).get("mode") === "dr");
const ROOT_PATH = DR_ONLY ? [{t: "dr"}] : [{t: "clusters"}];

// The location in the URL: every view is a browser history entry, so Back and
// Forward move between views and a copied URL opens the view it came from.
// It is a fragment, #/<segment>/<segment>, because the page loads its scripts
// by relative URL, which a real path would break. A segment is its layer, then
// =<id>, then ;<the remaining fields as JSON>, each URI-encoded. The log
// explorer owns #logs?<filter> (logs.jsx), which is the logs layer.
const hashOfPath = p => "#/" + p.map(s => {
  const {t, id, ...rest} = s;
  return encodeURIComponent(t) + (id != null ? "=" + encodeURIComponent(id) : "")
    + (Object.keys(rest).length ? ";" + encodeURIComponent(JSON.stringify(rest)) : "");
}).join("/");
function pathOfHash(hash) {
  const h = String(hash || "");
  if (/^#logs\b/.test(h)) return [{t: "logs"}];
  if (!h.startsWith("#/") || h.length < 3) return null;
  try {
    return h.slice(2).split("/").map(part => {
      const [head, rest] = part.split(";");
      const [t, id] = head.split("=");
      return Object.assign(rest ? JSON.parse(decodeURIComponent(rest)) : {}, {t: decodeURIComponent(t)}, id != null ? {id: decodeURIComponent(id)} : {});
    });
  } catch (e) { return null; }
}
// Layers that need the storage operator: hidden in DR-only mode.
const STORAGE_DR_LAYERS = ["pairs", "rpolicies", "slots", "replops", "zones", "mpaths", "appgroups"];

const LAYER_META = {
  clusters: {label: "Clusters", icon: "cluster"}, cluster: {icon: "cluster"},
  // any custom resource, by its object key (cr-view.jsx)
  cr: {icon: "list"},
  // the operations monitor (tasks.jsx), at the section level or under a cluster
  monitor: {label: "Tasks and operations", icon: "clock"}, work: {icon: "clock"},
  // the alerts derived from the objects (alerts.jsx)
  alerts: {label: "Alerts", icon: "bell"},
  // the fleet dashboard's sites (dashboard.jsx) and the access page
  sites: {label: "Sites", icon: "zone"}, site: {icon: "zone"}, access: {label: "Access", icon: "lock"},
  cp: {label: "Control plane", icon: "host"},
  hosts: {label: "Hosts", icon: "host"}, host: {icon: "host"},
  nodes: {label: "Storage nodes", icon: "node"}, node: {icon: "node"},
  devices: {label: "Devices", icon: "device"}, device: {icon: "device"},
  pools: {label: "Storage pools", icon: "pool"}, pool: {icon: "pool"},
  volumes: {label: "Logical volumes", icon: "volume"}, volume: {icon: "volume"},
  snapshots: {label: "Snapshots", icon: "camera"}, snapshot: {icon: "camera"},
  backups: {label: "Backups", icon: "cloud"}, backup: {icon: "cloud"},
  policies: {label: "Backup policies", icon: "clock"}, policy: {icon: "clock"},
  dr: {label: "Disaster recovery", icon: "shield"},
  quickprotect: {label: "Quick protect", icon: "shield"},
  connectcluster: {label: "Connect a cluster", icon: "cluster"},
  rejoin: {label: "Re-join clusters", icon: "cluster"},
  // DR hub (dr.simplyblock.io) — the detail layer name is the view-model kind
  plans: {label: "Protection plans", icon: "shield"}, pplan: {icon: "shield"},
  paths: {label: "DR paths", icon: "swap"}, drpath: {icon: "swap"},
  protectedapps: {label: "Protected applications", icon: "cluster"}, papp: {icon: "cluster"},
  rplans: {label: "Recovery plans", icon: "list"}, rplan: {icon: "list"},
  ractions: {label: "Recovery actions", icon: "clock"}, raction: {icon: "clock"},
  tests: {label: "Tests", icon: "camera"}, tbubble: {icon: "camera"},
  tschedules: {label: "Test schedules", icon: "clock"}, tsched: {icon: "clock"},
  restores: {label: "Restores", icon: "cloud"}, restore: {icon: "cloud"},
  siteprofiles: {label: "Site profiles", icon: "k8s"}, siteprofile: {icon: "k8s"},
  dhcpservers: {label: "DHCP servers", icon: "link"}, dhcpserver: {icon: "link"},
  sitedeploys: {label: "Site storage", icon: "cluster"}, sitedeploy: {icon: "cluster"},
  // AI-assisted discovery (discover.jsx): the per-site graph and the bundles
  aidisc: {label: "Discovery", icon: "k8s"}, dgraph: {icon: "k8s"},
  proposals: {label: "Proposals", icon: "list"}, drprop: {icon: "list"},
  logs: {label: "Logs", icon: "list"},
  drconfig: {label: "DR configuration", icon: "gauge"},
  slots: {label: "Replication slots", icon: "volume"}, slot: {icon: "volume"},
  replops: {label: "Operations", icon: "clock"}, replop: {icon: "clock"},
  pairs: {label: "Replication pairs", icon: "swap"}, pair: {icon: "swap"},
  rpolicies: {label: "Replication policies", icon: "shield"}, rpolicy: {icon: "shield"},
  zones: {label: "Zones", icon: "zone"}, zone: {icon: "zone"},
  cgroups: {label: "Consistency groups", icon: "link"}, cgroup: {icon: "link"},
  cgsnapshots: {label: "Group snapshots", icon: "camera"}, cgsnapshot: {icon: "camera"},
  migrations: {label: "Migrations", icon: "move"}, migration: {icon: "move"},
  k8s: {label: "Kubernetes", icon: "k8s"}, k8sc: {icon: "k8s"},
  discovery: {label: "Discovery & deployment", icon: "search"},
  deploywizard: {label: "Deploy a cluster", icon: "plus"},
  deployconfigs: {label: "Deployment documents", icon: "cluster"}, deployconfig: {icon: "cluster"},
  storageclasses: {label: "Storage classes", icon: "pool"}, storageclass: {icon: "pool"},
  pvcs: {label: "PVCs", icon: "volume"}, pvc: {icon: "volume"},
  buckets: {label: "Buckets", icon: "cloud"}, bucket: {icon: "cloud"},
  mpaths: {label: "Migration paths", icon: "move"}, mpath: {icon: "move"},
  appgroups: {label: "Application groups", icon: "cluster"}, appgroup: {icon: "cluster"}
};
const pC = cid => [{t: "clusters"}, {t: "cluster", id: cid}];
const pH = (cid, hid) => [...pC(cid), {t: "hosts"}, {t: "host", id: hid}];
const pN = (cid, nid) => [...pC(cid), {t: "nodes"}, {t: "node", id: nid}];
const pD = (cid, nid, did) => [...pN(cid, nid), {t: "devices"}, {t: "device", id: did}];
const pP = (cid, pid) => [...pC(cid), {t: "pools"}, {t: "pool", id: pid}];
const pV = (cid, pid, vid) => [...pP(cid, pid), {t: "volumes"}, {t: "volume", id: vid}];
const pPPlan = id => [{t: "dr"}, {t: "plans"}, {t: "pplan", id}];
const pDRPath = id => [{t: "dr"}, {t: "paths"}, {t: "drpath", id}];
const pPApp = id => [{t: "dr"}, {t: "protectedapps"}, {t: "papp", id}];
const pRPlan = id => [{t: "dr"}, {t: "rplans"}, {t: "rplan", id}];
const pRAction = id => [{t: "dr"}, {t: "ractions"}, {t: "raction", id}];
const pTBubble = id => [{t: "dr"}, {t: "tests"}, {t: "tbubble", id}];
const pTSched = id => [{t: "dr"}, {t: "tschedules"}, {t: "tsched", id}];
const pRestore = id => [{t: "dr"}, {t: "restores"}, {t: "restore", id}];
const pSProf = id => [{t: "dr"}, {t: "siteprofiles"}, {t: "siteprofile", id}];
const pDhcp = id => [{t: "dr"}, {t: "dhcpservers"}, {t: "dhcpserver", id}];
// a managed site's storage deployment belongs to the clusters, not to DR
const pSiteDeploy = id => [{t: "clusters"}, {t: "sitedeploys"}, {t: "sitedeploy", id}];
const pDGraph = id => [{t: "dr"}, {t: "aidisc"}, {t: "dgraph", id}];
const pDRProp = id => [{t: "dr"}, {t: "proposals"}, {t: "drprop", id}];
const pPair = id => [{t: "dr"}, {t: "pairs"}, {t: "pair", id}];
const pSlot = id => [{t: "dr"}, {t: "slots"}, {t: "slot", id}];
const pReplOp = id => [{t: "dr"}, {t: "replops"}, {t: "replop", id}];
const pRPol = id => [{t: "dr"}, {t: "rpolicies"}, {t: "rpolicy", id}];
const pZone = id => [{t: "dr"}, {t: "zones"}, {t: "zone", id}];
const pCg = (cid, gid) => [...pC(cid), {t: "cgroups"}, {t: "cgroup", id: gid}];
const pMig = (cid, id) => [...pC(cid), {t: "migrations"}, {t: "migration", id}];
const pBucket = (cid, id) => [...pC(cid), {t: "buckets"}, {t: "bucket", id}];
const pK = id => [{t: "k8s"}, {t: "k8sc", id}];
const pSc = (kid, id) => [...pK(kid), {t: "storageclasses"}, {t: "storageclass", id}];
const pDep = (kid, id) => [...pK(kid), {t: "deployconfigs"}, {t: "deployconfig", id}];
const pPvc = (kid, id) => [...pK(kid), {t: "pvcs"}, {t: "pvc", id}];
const pMp = id => [{t: "dr"}, {t: "mpaths"}, {t: "mpath", id}];
const pAg = (pid, id) => [...pMp(pid), {t: "appgroups"}, {t: "appgroup", id}];
const detailPath = o => o.kind === "cluster" ? pC(o.id)
  : o.kind === "deployconfig" ? pDep(o.k8sClusterId, o.id)
  : o.kind === "host" ? pH(o.clusterId, o.id)
  : o.kind === "node" ? pN(o.clusterId, o.id)
  : o.kind === "device" ? pD(o.clusterId, o.nodeId, o.id)
  : o.kind === "pool" ? pP(o.clusterId, o.id)
  : o.kind === "volume" ? pV(o.clusterId, o.poolId, o.id)
  : o.kind === "pplan" ? pPPlan(o.id)
  : o.kind === "drpath" ? pDRPath(o.id)
  : o.kind === "papp" ? pPApp(o.id)
  : o.kind === "rplan" ? pRPlan(o.id)
  : o.kind === "raction" ? pRAction(o.id)
  : o.kind === "tbubble" ? pTBubble(o.id)
  : o.kind === "tsched" ? pTSched(o.id)
  : o.kind === "restore" ? pRestore(o.id)
  : o.kind === "siteprofile" ? pSProf(o.id)
  : o.kind === "dhcpserver" ? pDhcp(o.id)
  : o.kind === "sitedeploy" ? pSiteDeploy(o.id)
  : o.kind === "dgraph" ? pDGraph(o.id)
  : o.kind === "drprop" ? pDRProp(o.id)
  : o.kind === "pair" ? pPair(o.id)
  : o.kind === "slot" ? pSlot(o.id)
  : o.kind === "replops" ? pReplOp(o.id)
  : o.kind === "rpolicy" ? pRPol(o.id)
  : o.kind === "zone" ? pZone(o.id)
  : o.kind === "mpath" ? pMp(o.id)
  : o.kind === "appgroup" ? pAg(o.pathId, o.id)
  : o.kind === "bucket" ? pBucket(o.clusterId, o.id)
  : o.kind === "k8sc" ? pK(o.id)
  : o.kind === "storageclass" ? pSc(o.k8sClusterId, o.id)
  : o.kind === "pvc" ? pPvc(o.k8sClusterId, o.id)
  : o.kind === "migration" ? pMig(o.sourceClusterId || o.clusterId, o.id)
  : o.kind === "cgroup" ? pCg(o.clusterId, o.id)
  : o.kind === "cgsnapshot" ? [...pCg(o.clusterId, o.cgId), {t: "cgsnapshots"}, {t: "cgsnapshot", id: o.id}]
  : o.kind === "snapshot" ? [...pV(o.clusterId, o.poolId, o.volumeId), {t: "snapshots"}, {t: "snapshot", id: o.id}]
  : o.kind === "backup" ? [...pV(o.clusterId, o.poolId, o.volumeId), {t: "backups"}, {t: "backup", id: o.id}]
  : [...pC(o.clusterId), {t: "policies"}, {t: "policy", id: o.id}];

const nameOf = o => o.hostname || o.name || (o.mode === "nvme" ? o.serial : o.blockdev) || o.serial || o.chainId || "";
const segLabel = s => s.t === "site" ? (s.id === "none" ? "No site" : s.id) : s.t === "work" ? String(s.id).split("/").pop() : s.t === "cr" ? String(s.id).split("/").slice(2).join(" ") : s.id ? (REG[s.id] ? nameOf(REG[s.id]) : shortId(s.id)) : LAYER_META[s.t].label;
const searchable = o => [nameOf(o), o.id, o.ip, o.mgmtIp, o.serial, o.pcie, o.blockdev, o.failureDomain,
  o.owner, o.storageClass, ...Object.entries(o.tags || {}).map(([k, v]) => `${k}=${v}`),
  o.physicalLabel, o.poolName, o.volumeName, o.chainId, o.bucket, o.type, o.finest,
  o.rack, o.cabinet, o.hostClass, o.location, o.region, o.mode,
  o.namespace, o.planName, o.pathName, o.from, o.to, o.appName, o.targetName, o.currentCluster, o.action, o.phase, o.verdict, o.schedule,
  o.replication && o.replication.policyName,
  o.sourceClusterId && regName(o.sourceClusterId), o.targetClusterId && regName(o.targetClusterId)
].filter(Boolean).join(" ").toLowerCase();
const healthOf = o => (STATUS_META[o.status] || {rank: 9}).rank;
const ioSum = o => ((o.iops || {}).r || 0) + ((o.iops || {}).w || 0);
const bwSum = o => ((o.bw || {}).r || 0) + ((o.bw || {}).w || 0);
const ts = o => Date.parse(o.createdAt || 0) || 0;

const SORTS = {
  health: {label: "Unhealthy first", cmp: (a, b) => healthOf(b) - healthOf(a) || nameOf(a).localeCompare(nameOf(b))},
  name: {label: "Name (A–Z)", cmp: (a, b) => nameOf(a).localeCompare(nameOf(b))},
  util: {label: "Utilization ↓", cmp: (a, b) => pct(b.capacity.used, b.capacity.total) - pct(a.capacity.used, a.capacity.total)},
  cap: {label: "Capacity ↓", cmp: (a, b) => b.capacity.total - a.capacity.total},
  iops: {label: "IOPS ↓", cmp: (a, b) => ioSum(b) - ioSum(a)},
  bw: {label: "Throughput ↓", cmp: (a, b) => bwSum(b) - bwSum(a)},
  newest: {label: "Newest first", cmp: (a, b) => ts(b) - ts(a)},
  oldest: {label: "Oldest first", cmp: (a, b) => ts(a) - ts(b)},
  size: {label: "Size ↓", cmp: (a, b) => b.capacity.total - a.capacity.total},
  free: {label: "Free devices ↓", cmp: (a, b) => (b.counts.free || 0) - (a.counts.free || 0)},
  backlog: {label: "Backlog ↓", cmp: (a, b) => (b.backlog || 0) - (a.backlog || 0)},
  members: {label: "Volumes ↓", cmp: (a, b) => (b.counts.volumes || 0) - (a.counts.volumes || 0)},
  slots: {label: "Slots ↓", cmp: (a, b) => (b.counts.slots || 0) - (a.counts.slots || 0)},
  hosts: {label: "Hosts ↓", cmp: (a, b) => (b.counts.hosts || 0) - (a.counts.hosts || 0)},
  rtt: {label: "Latency ↑", cmp: (a, b) => (a.link ? a.link.rtt_ms : 0) - (b.link ? b.link.rtt_ms : 0)}
};
const SORT_KEYS = {
  cluster: ["health", "name", "util", "cap", "iops", "bw"],
  host: ["health", "free", "name", "cap"],
  node: ["health", "name", "util", "cap", "iops", "bw"],
  device: ["health", "name", "util", "cap", "iops", "bw"],
  pool: ["health", "name", "util", "cap"],
  volume: ["health", "name", "util", "cap", "iops", "bw", "newest"],
  snapshot: ["newest", "oldest", "size", "name"],
  backup: ["newest", "oldest", "size", "name", "health"],
  policy: ["name", "members"],
  pplan: ["health", "name", "newest"], drpath: ["health", "name", "newest"], papp: ["health", "name", "newest"],
  rplan: ["health", "name", "newest"], raction: ["newest", "health", "name", "oldest"], tbubble: ["newest", "health", "name", "oldest"],
  tsched: ["health", "name", "newest"], restore: ["newest", "health", "name"], siteprofile: ["health", "name"], dhcpserver: ["health", "name"], sitedeploy: ["health", "name", "newest"],
  pair: ["health", "name", "slots", "newest"],
  slot: ["health", "name", "newest"],
  replops: ["newest", "health", "name"],
  rpolicy: ["health", "slots", "name", "newest"],
  zone: ["name", "hosts", "cap"],
  cgroup: ["health", "name", "members", "cap"],
  cgsnapshot: ["newest", "oldest", "size", "name"],
  migration: ["health", "name", "newest", "members"],
  k8sc: ["health", "name", "members"],
  storageclass: ["name", "members", "cap"],
  pvc: ["health", "name", "cap", "newest"],
  bucket: ["health", "name", "util", "cap", "newest"]
};

const clusterOf = seg => seg.t === "cluster" ? seg.id : (REG[seg.id] || {}).clusterId;
// Each view advertises the surface that actually backs it: a CRD, a core object,
// or an operator /proposed collection for the kinds v1alpha1 does not model yet.
const G_ = "/apis/storage.simplyblock.io/v1alpha2/namespaces/{ns}";
const crd = (p, sel) => `GET ${G_}/${p}${sel ? "?labelSelector=" + sel.replace("storage.simplyblock.io/", "…/") : ""}`;
const crd1 = p => `GET ${G_}/${p}/{name}`;
const prop = p => `GET /operator/v1/proposed/${p}`;
const drcrd = (p, ns) => `GET /apis/dr.simplyblock.io/v1alpha1${ns ? "/namespaces/{ns}" : ""}/${p}`;
const OWNER = "storage.simplyblock.io/owner-name";
const CLUS = "storage.simplyblock.io/cluster";
const PV = "/api/v1/persistentvolumes";
const VIEWS = {
  hosts: {kind: "host",
    load: p => p.t === "zone" ? api.zoneHosts(p.id) : p.t === "k8sc" ? api.k8sHosts(p.id) : api.hosts(p.id),
    api: p => prop(`hosts?scope=${p.t === "zone" ? "zones" : p.t === "k8sc" ? "k8s-clusters" : "clusters"}`)},
  nodes: {kind: "node",
    load: p => p.t === "host" ? api.nodes(clusterOf(p)).then(ns => ns.filter(n => n.hostId === p.id)) : api.nodes(p.id),
    api: p => crd("storagenodes", p.t === "host" ? OWNER : CLUS)},
  devices: {kind: "device", load: p => p.t === "cluster" ? api.clusterDevices(p.id) : api.devices(p.id), api: p => crd("storagedevices", p.t === "cluster" ? CLUS : "storage.simplyblock.io/node")},
  pools: {kind: "pool", load: p => api.pools(p.id), api: () => crd("storagepools", CLUS)},
  volumes: {kind: "volume",
    load: p => p.t === "rpolicy" ? api.rpolicyVolumes(p.id) : p.t === "cgroup" ? api.cgroupVolumes(p.id)
      : p.t === "migration" ? api.migrationVolumes(p.id) : p.t === "appgroup" ? api.appGroupVolumes(p.id)
      : p.t === "pool" ? api.poolVolumes(p.id) : api.clusterVolumes(p.id),
    api: p => p.t === "appgroup" ? prop("app-groups/{uuid}/lvols") : ["rpolicy", "cgroup", "migration"].includes(p.t) ? prop(`${p.t}s/{uuid}/lvols`)
      : `GET ${PV}?labelSelector=storage.simplyblock.io/${p.t === "pool" ? "pool" : "cluster"}`},
  cgroups: {kind: "cgroup", load: p => api.cgroups(p.id), api: () => prop("consistency-groups?cluster={uuid}")},
  k8s: {kind: "k8sc", load: () => api.k8sClusters(), api: () => prop("kubernetes-clusters")},
  deployconfigs: {kind: "deployconfig",
    load: p => p.t === "k8sc" ? api.k8sDeployConfigs(p.id) : api.deployConfigs(),
    api: () => crd("clusterdeploymentconfigs")},
  mpaths: {kind: "mpath", load: () => api.mpaths(), api: () => prop("migration-paths")},
  appgroups: {kind: "appgroup", load: p => api.mpathGroups(p.id), api: () => prop("migration-paths/{uuid}/app-groups")},
  // ---- DR hub: every layer is a CR list, scoped client-side by the parent ----
  plans: {kind: "pplan", load: () => drhub.plans(), api: () => drcrd("protectionplans")},
  paths: {kind: "drpath",
    load: p => p.t === "pplan" ? drhub.planPaths(p.id) : p.t === "siteprofile" ? drhub.siteProfilePaths(p.id) : drhub.paths(),
    api: () => drcrd("drpaths")},
  protectedapps: {kind: "papp",
    load: p => p.t === "pplan" ? drhub.planApps(p.id) : p.t === "drpath" ? drhub.pathApps(p.id) : drhub.apps(),
    api: () => drcrd("protectedapplications", true)},
  rplans: {kind: "rplan", load: p => p.t === "drpath" ? drhub.pathRPlans(p.id) : drhub.rplans(), api: () => drcrd("recoveryplans", true)},
  ractions: {kind: "raction",
    load: p => p.t === "papp" ? drhub.appActions(p.id) : p.t === "rplan" ? drhub.rplanActions(p.id) : p.t === "drpath" ? drhub.pathActions(p.id) : drhub.actions(),
    api: () => drcrd("recoveryactions", true)},
  tests: {kind: "tbubble",
    load: p => p.t === "papp" ? drhub.appTests(p.id) : p.t === "rplan" ? drhub.rplanTests(p.id) : p.t === "drpath" ? drhub.pathTests(p.id) : p.t === "tsched" ? drhub.scheduleTests(p.id) : drhub.tests(),
    api: () => drcrd("testbubbles", true)},
  tschedules: {kind: "tsched", load: p => p.t === "papp" ? drhub.appSchedules(p.id) : drhub.schedules(), api: () => drcrd("testschedules", true)},
  restores: {kind: "restore", load: p => p.t === "papp" ? drhub.appRestores(p.id) : drhub.restores(), api: () => drcrd("restoreactions", true)},
  siteprofiles: {kind: "siteprofile", load: () => drhub.siteProfiles(), api: () => "GET /apis/sitemap.simplyblock.io/v1alpha1/siteprofiles"},
  dhcpservers: {kind: "dhcpserver", load: p => p.t === "siteprofile" ? drhub.siteDHCPServers(p.id) : drhub.dhcpServers(), api: () => "GET /apis/sitemap.simplyblock.io/v1alpha1/dhcpservers"},
  sitedeploys: {kind: "sitedeploy", load: () => drhub.siteDeploys(), api: () => "GET /apis/storage.simplyblock.io/v1alpha2/storagesitedeployments"},
  storageclasses: {kind: "storageclass",
    load: p => p.t === "pool" ? api.poolStorageClasses(p.id) : api.k8sStorageClasses(p.id),
    api: () => "GET /apis/storage.k8s.io/v1/storageclasses"},
  pvcs: {kind: "pvc",
    load: p => p.t === "storageclass" ? api.storageClassPvcs(p.id) : p.t === "k8sc" ? api.k8sPvcs(p.id)
      : p.t === "protectedapp" ? api.protectedAppPvcs(p.id) : api.pvcs(),
    api: () => "GET /api/v1/namespaces/{ns}/persistentvolumeclaims"},
  buckets: {kind: "bucket", load: p => api.buckets(p.id), api: () => prop("buckets?cluster={uuid}")},
  migrations: {kind: "migration",
    load: p => p.t === "cluster" ? api.migrations(p.id) : api.allMigrations(),
    api: p => prop(p.t === "cluster" ? "migrations?cluster={uuid}" : "migrations")},
  cgsnapshots: {kind: "cgsnapshot", load: p => api.cgSnapshots(p.id), api: () => prop("cg-snapshots?group={uuid}")},
  // replication reads three CRD lists and joins them: the resources reference
  // each other by name and carry no rollups
  pairs: {kind: "pair", load: () => api.pairs(), api: () => crd("replicationpairs")},
  slots: {kind: "slot",
    load: p => p.t === "rpolicy" ? api.policySlots(p.id) : p.t === "pair" ? api.pairSlots(p.id) : api.slots(),
    api: () => crd("replicationslots")},
  replops: {kind: "replops",
    load: p => (p.t === "rpolicy" || p.t === "pair") ? api.refReplOps((REG[p.id] || {}).name) : api.replOps(),
    api: () => crd("replicationops")},
  rpolicies: {kind: "rpolicy",
    load: p => p.t === "pair" ? api.pairRPolicies(p.id) : p.t === "cluster" ? api.rpolicies(p.id) : api.allRPolicies(),
    api: () => crd("replicationpolicies")},
  zones: {kind: "zone",
    load: p => p.t === "cluster" ? api.clusterZones(p.id) : p.t === "k8sc" ? api.k8sZones(p.id) : api.zones(),
    api: () => prop("zones")},
  snapshots: {kind: "snapshot",
    load: p => api.snapshots(p.t === "volume" ? "lvols" : p.t === "pool" ? "pools" : "clusters", p.id),
    api: () => prop("snapshots?parent={uuid}")},
  backups: {kind: "backup",
    load: p => api.backups(p.t === "volume" ? "lvols" : p.t === "pool" ? "pools" : "clusters", p.id),
    api: () => crd("storagebackups", CLUS)},
  policies: {kind: "policy", load: p => api.policies(p.id), api: () => prop("backup-policies?cluster={uuid}")},
  clusters: {kind: "cluster",
    load: p => p.t === "zone" ? api.zoneClusters(p.id) : p.t === "k8sc" ? api.k8sStorageClusters(p.id) : api.clusters(),
    api: () => crd("storageclusters")}
};
const DETAIL_API = {
  cluster: crd1("storageclusters"), node: crd1("storagenodes"), device: crd1("storagedevices"),
  pool: crd1("storagepools"), backup: crd1("storagebackups"),
  host: "GET /api/v1/nodes/{name}", volume: `GET ${PV}/{name}`,
  storageclass: "GET /apis/storage.k8s.io/v1/storageclasses/{name}",
  pvc: "GET /api/v1/namespaces/{ns}/persistentvolumeclaims/{name}",
  snapshot: prop("snapshots/{uuid}"), policy: prop("backup-policies/{uuid}"),
  pplan: drcrd("protectionplans/{name}"), drpath: drcrd("drpaths/{name}"), papp: drcrd("protectedapplications/{name}", true),
  rplan: drcrd("recoveryplans/{name}", true), raction: drcrd("recoveryactions/{name}", true), tbubble: drcrd("testbubbles/{name}", true),
  tsched: drcrd("testschedules/{name}", true), restore: drcrd("restoreactions/{name}", true), siteprofile: "GET /apis/sitemap.simplyblock.io/v1alpha1/siteprofiles/{name}",
  dhcpserver: "GET /apis/sitemap.simplyblock.io/v1alpha1/dhcpservers/{name}",
  sitedeploy: "GET /apis/storage.simplyblock.io/v1alpha2/namespaces/{ns}/storagesitedeployments/{name}",
  dgraph: drcrd("discoverygraphs/{name}"), drprop: drcrd("drproposals/{name}", true),
  pair: crd1("replicationpairs"), rpolicy: crd1("replicationpolicies"),
  slot: crd1("replicationslots"), replops: crd1("replicationops"),
  zone: prop("zones/{uuid}"), cgroup: prop("consistency-groups/{uuid}"),
  cgsnapshot: prop("cg-snapshots/{uuid}"), migration: prop("migrations/{uuid}"),
  k8sc: prop("kubernetes-clusters/{uuid}"), bucket: prop("buckets/{uuid}"),
  mpath: prop("migration-paths/{uuid}"), appgroup: prop("app-groups/{uuid}"),
  deployconfig: crd1("clusterdeploymentconfigs")};

// The source each screen names must be the one that served it: the control
// plane API for storage read from it (cpapi.jsx), OCM and the dr-agents'
// inventory for Kubernetes clusters on a hub without the operator API.
if (cp.on()) {
  const CPV = "GET /controlplane/api/v2/clusters";
  VIEWS.clusters.api = p => p.t === "k8sc" ? `${CPV}/ (matched to the site by its storage nodes)` : `${CPV}/`;
  VIEWS.nodes.api = () => `${CPV}/{cluster}/storage-nodes/`;
  VIEWS.devices.api = () => `${CPV}/{cluster}/storage-nodes/{node}/devices/`;
  VIEWS.pools.api = () => `${CPV}/{cluster}/storage-pools/`;
  const volumesApi = VIEWS.volumes.api;
  VIEWS.volumes.api = p => ["pool", "cluster"].includes(p.t) ? `${CPV}/{cluster}/storage-pools/{pool}/volumes/` : volumesApi(p);
  VIEWS.snapshots.api = () => `${CPV}/{cluster}/storage-pools/{pool}/snapshots/`;
  Object.assign(DETAIL_API, {cluster: `${CPV}/{id}/`, node: `${CPV}/{cluster}/storage-nodes/{id}/`,
    device: `${CPV}/{cluster}/storage-nodes/{node}/devices/{id}/`, pool: `${CPV}/{cluster}/storage-pools/{id}/`,
    volume: `${CPV}/{cluster}/storage-pools/{pool}/volumes/{id}/`, snapshot: `${CPV}/{cluster}/storage-pools/{pool}/snapshots/{id}/`});
}
if (!upstreamOn("operator")) {
  const OCM = "GET /apis/cluster.open-cluster-management.io/v1/managedclusters";
  const INV = "GET /apis/sitemap.simplyblock.io/v1alpha1/siteprofiles (status.inventory)";
  VIEWS.k8s.api = () => `${OCM} + ${INV}`;
  VIEWS.zones.api = () => INV;
  Object.assign(DETAIL_API, {k8sc: `${OCM}/{name} + ${INV}`, zone: INV});
}

const KIND_LABEL = {cluster: "cluster", host: "host", node: "storage node", device: "device", pool: "storage pool",
  volume: "logical volume", snapshot: "snapshot", backup: "backup", policy: "backup policy",
  pplan: "protection plan", drpath: "DR path", papp: "protected application", rplan: "recovery plan", raction: "recovery action",
  tbubble: "test", tsched: "test schedule", restore: "restore", siteprofile: "site profile", dhcpserver: "DHCP server", sitedeploy: "site storage deployment",
  pair: "replication pair", rpolicy: "replication policy",
  slot: "replication slot", replops: "replication operation", zone: "zone",
  cgroup: "consistency group", cgsnapshot: "group snapshot", migration: "migration",
  k8sc: "Kubernetes cluster", storageclass: "storage class", pvc: "persistent volume claim", bucket: "bucket",
  deployconfig: "deployment document", mpath: "migration path", appgroup: "application group"};

function ErrorState({error, onRetry, kind, onUp, upLabel}) {
  // the source of this screen is not part of this deployment: a fact about
  // the installation, not a failure, so no retry and no red
  if (error.reason === "NotInDeployment") {
    return (
      <div className="empty" data-state="not-in-deployment">
        <Icon n="link" s={24} c="var(--dim2)" />
        <b style={{color: "var(--text)"}}>Not available in this deployment</b>
        <span style={{maxWidth: 480}}>{error.message}.</span>
        {error.path && <span className="mono" style={{fontSize: 10.5, color: "var(--dim2)"}}>{error.path}</span>}
        {onUp && <button className="chip" style={{marginTop: 8}} onClick={onUp}>Back to {upLabel}</button>}
      </div>
    );
  }
  if (error.status === 501) {
    return (
      <div className="empty">
        <Icon n="link" s={24} c="var(--warn)" />
        <b style={{color: "var(--text)"}}>Not available on this cluster</b>
        <span style={{maxWidth: 480}}>{error.message}</span>
        <span style={{maxWidth: 480, color: "var(--dim2)"}}>Snapshot replication itself still works here — it is the orchestration of asynchronous replication that is unavailable on this cluster.</span>
        {onUp && <button className="chip" style={{marginTop: 8}} onClick={onUp}>Back to {upLabel}</button>}
      </div>
    );
  }
  if (error.status === 403) {
    return (
      <div className="empty">
        <Icon n="shield" s={24} c="var(--warn)" />
        <b style={{color: "var(--text)"}}>Forbidden</b>
        <span style={{maxWidth: 480}}>{error.message}</span>
        <span style={{maxWidth: 480, color: "var(--dim2)"}}>This is a 403 from the API server, not an empty collection — the objects may well exist. Ask the scope's admin for a grant.</span>
        {onUp && <button className="chip" style={{marginTop: 8}} onClick={onUp}>Back to {upLabel}</button>}
      </div>
    );
  }
  if (error.status === 404) {
    return (
      <div className="empty">
        <Icon n="alert" s={24} c="var(--dim2)" />
        <b style={{color: "var(--text)"}}>This {KIND_LABEL[kind] || "object"} no longer exists</b>
        <span style={{maxWidth: 440}}>It was removed from the control plane, or this link points at an object from an earlier deployment.</span>
        <span className="mono" style={{fontSize: 10.5}}>404 · {API}{error.path}</span>
        {onUp && <button className="chip" style={{marginTop: 8}} onClick={onUp}>Back to {upLabel}</button>}
      </div>
    );
  }
  return (
    <div className="empty">
      <Icon n="alert" s={24} c="var(--bad)" />
      <b style={{color: "var(--text)"}}>{error.source ? `The ${error.source} answered with an error` : "Could not reach the Kubernetes API"}</b>
      <span style={{maxWidth: 420}}>{error.status ? `HTTP ${error.status} — ` : ""}{error.message}</span>
      <span className="mono" style={{fontSize: 10.5}}>{error.source === "control plane API" ? window.SB_CONFIG.cpBase
        : (error.path || "").startsWith("/apis") || (error.path || "").startsWith("/api/") ? API : window.SB_CONFIG.operatorBase}{error.path}</span>
      <button className="chip" style={{marginTop: 8}} onClick={onRetry}><Icon n="refresh" s={12} />Retry</button>
    </div>
  );
}

function Toolbar({items, kind, scope, q, setQ, sort, setSort, filters, setFilters, density, setDensity, count, onRefresh, extra}) {
  const counts = {};
  items.forEach(o => counts[o.status] = (counts[o.status] || 0) + 1);
  const order = Object.keys(counts).sort((a, b) => (STATUS_META[b] || {rank: 0}).rank - (STATUS_META[a] || {rank: 0}).rank);
  const keys = SORT_KEYS[kind] || ["name"];
  return (
    <div className="toolbar">
      <div className="search"><Icon n="search" s={13} c="var(--dim2)" />
        <input value={q} placeholder="Search name, UUID, IP, serial…  ( / )" onChange={e => setQ(e.target.value)} />
        {q && <button onClick={() => setQ("")} style={{display: "flex", color: "var(--dim2)"}}><Icon n="x" s={11} /></button>}
      </div>
      {scope && <span className="scopepill" title="Results are pre-filtered to this scope"><Icon n={LAYER_META[scope.t].icon} s={11} />{scope.label}</span>}
      <div className="chips">
        {order.length > 1 && order.map(s => (
          <button key={s} className={"chip" + (filters.includes(s) ? " on" : "")} onClick={() => setFilters(filters.includes(s) ? filters.filter(x => x !== s) : [...filters, s])}>
            <Dot c={(STATUS_META[s] || {}).c} />{(STATUS_META[s] || {}).label || s}<span className="n">{counts[s]}</span>
          </button>
        ))}
        {filters.length > 0 && <button className="chip" onClick={() => setFilters([])}><Icon n="x" s={10} />clear</button>}
      </div>
      <div className="spacer"></div>
      <span className="count">{count === items.length ? items.length : `${count} / ${items.length}`}</span>
      <select className="sel" value={sort} onChange={e => setSort(e.target.value)} title="Sort tiles">
        {keys.map(k => <option key={k} value={k}>{SORTS[k].label}</option>)}
      </select>
      <div className="seg">
        {[["380px", "S"], ["340px", "M"], ["290px", "L"]].map(([v, l], i) => (
          <button key={v} className={density === v ? "on" : ""} title={["Spacious", "Balanced", "Compact"][i]} onClick={() => setDensity(v)}>{l}</button>
        ))}
      </div>
      <button className="chip" onClick={onRefresh} title="Refresh from the Kubernetes API"><Icon n="refresh" s={12} /></button>
      {extra}
    </div>
  );
}

function DiscoveryView({kid, nav}) {
  const {data: k, loading, error, reload} = useResource("dv|" + kid, () => api.k8sCluster(kid));
  if (error) return <div className="scroll"><ErrorState error={error} onRetry={reload} kind="k8sc" /></div>;
  if (loading || !k) return <div className="scroll"><div className="stats">
    {Array.from({length: 4}).map((_, i) => <div className="skel" key={i} style={{height: 62}}></div>)}</div></div>;
  return (
    <div className="scroll">
      <div className="dhead"><div style={{flex: 1, minWidth: 0}}>
        <h1>Discovery &amp; deployment</h1>
        <div className="mdesc" style={{marginTop: 4}}>The control plane and the operator are installed with Helm, outside this console. From here on the operator does the work: it discovers what hardware <b>{k.name}</b> has, and a deployment document turns that into a storage cluster.</div>
      </div></div>
      <DiscoveryPanel k={k} nav={nav} />
    </div>
  );
}

const TILE = {cluster: ClusterTile, host: HostTile, node: NodeTile, device: DeviceTile, pool: PoolTile,
  volume: VolumeTile, snapshot: SnapshotTile, backup: BackupTile, policy: PolicyTile,
  pplan: PPlanTile, drpath: DRPathTile, papp: PAppTile, rplan: RPlanTile, raction: RActionTile, tbubble: TBubbleTile,
  tsched: TSchedTile, restore: RestoreTile, siteprofile: SiteProfileTile, dhcpserver: DHCPServerTile, sitedeploy: SiteDeployTile, pair: PairTile, rpolicy: RPolicyTile,
  slot: SlotTile, replops: ReplOpsTile, zone: ZoneTile, cgroup: CgroupTile, cgsnapshot: CgSnapshotTile,
  migration: MigrationTile, k8sc: K8sTile, storageclass: StorageClassTile, pvc: PvcTile, bucket: BucketTile,
  deployconfig: DeployConfigTile, mpath: MPathTile, appgroup: AppGroupTile};
const TKEY = {cluster: "c", host: "h", node: "n", device: "d", pool: "p", volume: "v", snapshot: "s",
  backup: "b", pplan: "o", drpath: "o", papp: "o", rplan: "o", raction: "o", tbubble: "o", tsched: "o", restore: "o", siteprofile: "o", dhcpserver: "o", sitedeploy: "o", policy: "p", pair: "p", rpolicy: "p",
  slot: "s", replops: "o", zone: "s", cgroup: "g", cgsnapshot: "s", migration: "m", k8sc: "k", storageclass: "s", pvc: "p", bucket: "b",
  deployconfig: "d", mpath: "m", appgroup: "g"};

const kindPlural = kind => {
  const l = KIND_LABEL[kind] || kind;
  return /(s|ss|y)$/.test(l) && !/[aeiou]y$/.test(l) ? l.replace(/y$/, "ies") : l + "s";
};

function OverviewView({seg, parent, nav, prefs, rev, up, upLabel}) {
  const {q, setQ, sort, setSort, filters, setFilters, density, setDensity} = prefs;
  const [sel, setSel] = useState([]);
  const XF0 = {sc: "", ann: "", tag: "", region: "", feat: ""};
  const [xf, setXf] = useState(XF0);
  useEffect(() => { setXf(XF0); }, [seg.t, parent && parent.id]);
  // S3 tag filter: "key" matches any bucket carrying the key, "key=value" exact
  const tagMatch = (o, t) => {
    if (!t) return true;
    const [k, v] = t.split("=").map(s => s.trim());
    const tags = o.tags || {};
    return v === undefined ? Object.keys(tags).some(x => x.toLowerCase().includes(k.toLowerCase()))
      : Object.entries(tags).some(([x, y]) => x.toLowerCase() === k.toLowerCase() && String(y).toLowerCase() === v.toLowerCase());
  };
  const featMatch = (o, f) => !f || (f === "versioned" ? o.versioning : f === "locked" ? o.objectLock : f === "public" ? o.access && o.access.public
    : f === "replicated" ? !!o.replication : f === "unreplicated" ? !o.replication : f === "encrypted" ? o.encrypted : f === "lifecycle" ? (o.lifecycle || []).length > 0 : true);
  const cfg = VIEWS[seg.t];
  const key = seg.t + "|" + (parent ? parent.id : "") + "|" + rev;
  const {data, loading, error, reload} = useResource(key, () => cfg.load(parent || {}), 6000);
  const acc = useAccess();
  // §5.1/§5.2: whole scopes the caller cannot see are hidden (scope discovery);
  // inside a visible scope the API server's list is shown as returned.
  const items = useMemo(() => (data || []).filter(o => acc.canRead(o)), [data, acc.state.user, acc.state.rules]);
  const keys = SORT_KEYS[cfg.kind] || ["name"];
  const activeSort = keys.includes(sort) ? sort : keys[0];
  const filtered = useMemo(() => {
    const s = q.trim().toLowerCase();
    return items.filter(o => (!filters.length || filters.includes(o.status)) && (!s || searchable(o).includes(s))
        && (!xf.sc || o.storageClass === xf.sc)
        && (!xf.ann || Object.keys(o.annotations || {}).includes(xf.ann))
        && tagMatch(o, xf.tag) && (!xf.region || o.region === xf.region) && featMatch(o, xf.feat))
      .sort(SORTS[activeSort].cmp);
  }, [data, q, activeSort, filters, xf.sc, xf.ann, xf.tag, xf.region, xf.feat]);
  const T = TILE[cfg.kind], tk = TKEY[cfg.kind];
  // "New …" is a create on the entity that owns this layer, evaluated against
  // the parent object (a pool is created in a cluster, a cluster on a k8s cluster)
  const parentObj = parent && parent.id ? (REG[parent.id] || {kind: parent.t, id: parent.id}) : null;
  const createKind = seg.t === "clusters" ? "k8sc" : seg.t === "deployconfigs" ? "deployconfig" : cfg.kind;
  const mayCreate = seg.t === "clusters" ? acc.canAnywhere("create", "k8scluster") : acc.canCreateIn(createKind, parentObj);
  const createWhy = mayCreate ? "" : seg.t === "clusters" ? "Needs create on nodepoolallocations at cluster scope" : acc.whyCreateIn(createKind, parentObj);
  // §5.5: a denied create is disabled with the reason, not hidden
  const mayLabel = acc.canAnywhere("create", "labelrequest");
  const labelWhy = mayLabel ? "" : "Needs create on labelrequests.dr.simplyblock.io: labels are applied through a LabelRequest";
  const gateCreate = el => !el ? null : mayCreate ? el : React.cloneElement(el, {disabled: true, title: createWhy, onClick: undefined});
  // §5.1: a scope the caller may not read is a 403, not an empty list
  const layerProbe = parentObj && parentObj.kind ? Object.assign({kind: cfg.kind}, parentObj.kind === "cluster" ? {clusterId: parentObj.id} : parentObj.kind === "pool" ? {poolId: parentObj.id, clusterId: parentObj.clusterId}
    : parentObj.kind === "k8sc" ? {k8sClusterId: parentObj.id} : parentObj.kind === "protectedapp" ? {appId: parentObj.id, clusterId: parentObj.sourceClusterId} : {clusterId: parentObj.clusterId}) : null;
  const layerEntity = KIND_ENTITY[cfg.kind] || "storagecluster";
  // …unless scope discovery shows a child of this layer the caller may see (a pool in its own sb-sp-* namespace)
  const childVisible = parentObj && acc.state.scopes && ((cfg.kind === "pool" && acc.state.scopes.pools.some(p => p.clusterId === parentObj.id && p.visible))
    || (cfg.kind === "protectedapp" && acc.state.scopes.apps.some(a => a.clusterId === parentObj.id && a.visible)) || (cfg.kind === "cluster" && acc.state.scopes.clusters.some(x => x.k8sIds.includes(parentObj.id) && x.visible)));
  const forbidden = layerProbe && acc.state.ready && !acc.state.incomplete && !childVisible && acc.nsOf(layerEntity, layerProbe).length > 0 && !acc.can("read", layerEntity, layerProbe);
  const bad = items.filter(o => healthOf(o) >= 3).length;
  const scope = parent && parent.id && parent.t !== "cluster" ? {t: parent.t, label: segLabel(parent)} : null;
  const prepScope = parent && parent.t === "cluster" ? parent.id : null;
  const candidates = cfg.kind === "host" ? items.filter(o => o.status === "discovered") : [];
  const isPvc = cfg.kind === "pvc";
  const isBucket = cfg.kind === "bucket";
  const regions = isBucket ? [...new Set(items.map(o => o.region).filter(Boolean))].sort() : [];
  const tagKeys = isBucket ? [...new Set(items.flatMap(o => Object.keys(o.tags || {})))].sort() : [];
  const scNames = isPvc ? [...new Set(items.map(o => o.storageClass))].sort() : [];
  const annKeys = isPvc ? [...new Set(items.flatMap(o => Object.keys(o.annotations || {})))].sort() : [];
  const select = cfg.kind === "host" ? {
    has: id => sel.includes(id),
    toggle: id => setSel(s => s.includes(id) ? s.filter(x => x !== id) : s.concat(id))
  } : null;
  const prepare = async () => {
    try { await api.hostsPrepare(prepScope || clusterOf(parent), sel); window.__toast(`Inspection pod scheduled on ${sel.length} node(s)`); setSel([]); reload(); }
    catch (e) { window.__toast(e.message); }
  };

  if (error) return <div className="scroll"><ErrorState error={error} onRetry={reload} kind={parent ? parent.t : cfg.kind} onUp={up} upLabel={upLabel} /></div>;
  if (forbidden) return <div className="scroll"><ErrorState error={{status: 403, message: `You may not list ${kindPlural(cfg.kind)} in this ${KIND_LABEL[parentObj.kind] || "scope"}. ${acc.why("read", layerEntity, layerProbe)}.`}} onRetry={() => acc.load()} kind={parent.t} onUp={up} upLabel={upLabel} /></div>;
  return (
    <>
      <Toolbar {...{items, q, setQ, filters, setFilters, density, setDensity}} kind={cfg.kind} scope={scope}
        sort={activeSort} setSort={setSort} count={filtered.length} onRefresh={reload}
        extra={seg.t === "clusters" ? <><button className="btn sitestorage" onClick={() => nav.siteStorage()}><Icon n="cluster" s={12} />Site storage</button>{gateCreate(<button className="btn primary" onClick={() => window.__ui.dialog(deployFromDialog(nav), {kind: "cluster", id: "new"})}><Icon n="plus" s={12} />Deploy cluster</button>)}</>
          // labelling goes through a LabelRequest: its own permission, not "create a cluster"
          : seg.t === "k8s" ? (mayLabel ? <button className="btn labelsbtn" onClick={() => window.__ui.dialog(labelDialog(), {kind: "labels", id: "new"})}><Icon n="list" s={12} />Label for DR</button>
            : React.cloneElement(<button className="btn labelsbtn" onClick={() => window.__ui.dialog(labelDialog(), {kind: "labels", id: "new"})}><Icon n="list" s={12} />Label for DR</button>, {disabled: true, title: labelWhy, onClick: undefined}))
          : gateCreate(seg.t === "__none__" ? null
          : seg.t === "deployconfigs" && parent && parent.t === "k8sc" ? <button className="btn primary" onClick={() => nav.deployWizard(parent.id)}><Icon n="plus" s={12} />Deploy a cluster</button>
          : seg.t === "pools" && parent && parent.t === "cluster" ? <button className="btn primary" onClick={() => window.__ui.dialog(newPoolDialog(REG[parent.id] || {id: parent.id, name: "this cluster"}), {kind: "pool", id: "new"})}><Icon n="plus" s={12} />New pool</button>
          : seg.t === "plans" ? <button className="btn primary" onClick={() => window.__ui.dialog(newPPlanDialog(), {kind: "pplan", id: "new"})}><Icon n="plus" s={12} />New plan</button>
          : seg.t === "paths" ? <button className="btn primary" onClick={() => drhub.plans().then(ps => window.__ui.dialog(newPathDialog(ps), {kind: "drpath", id: "new"}))}><Icon n="plus" s={12} />Declare path</button>
          : seg.t === "protectedapps" ? <button className="btn primary" onClick={() => Promise.all([drhub.plans(), drhub.config().catch(() => null)]).then(([ps, c]) => window.__ui.dialog(protectAppDialogDR(ps, c), {kind: "papp", id: "new"}))}><Icon n="shield" s={12} />Protect application</button>
          : seg.t === "rplans" ? <button className="btn primary" onClick={() => Promise.all([drhub.paths(), drhub.apps()]).then(([ps, as]) => window.__ui.dialog(newRPlanDialog(ps, as), {kind: "rplan", id: "new"}))}><Icon n="plus" s={12} />New recovery plan</button>
          : seg.t === "sitedeploys" ? <button className="btn primary" onClick={() => Promise.all([drhub.managedClusters(), drhub.siteProfiles().catch(() => []), drhub.siteDeploys()]).then(([mcs, sps, sds]) => window.__ui.dialog(deploySiteDialog(mcs.length ? mcs.map(m => m.metadata.name) : sps.map(s => s.name), sds.map(d => d.site)), {kind: "sitedeploy", id: "new"}))}><Icon n="plus" s={12} />Deploy storage</button>
          : seg.t === "dhcpservers" ? <button className="btn primary" onClick={() => drhub.siteProfiles().then(ss => window.__ui.dialog(newDHCPServerDialog(parent && parent.t === "siteprofile" && REG[parent.id] ? [REG[parent.id].name] : ss.map(s => s.name), ss), {kind: "dhcpserver", id: "new"}))}><Icon n="plus" s={12} />Register DHCP server</button>
          : seg.t === "pairs" ? <button className="btn primary" onClick={() => window.__ui.dialog(newPairDialog(), {kind: "pair", id: "new"})}><Icon n="plus" s={12} />New pair</button>
          : seg.t === "rpolicies" ? <button className="btn primary" onClick={() => window.__ui.dialog(newReplPolicyDialog(parent && parent.t === "pair" ? REG[parent.id] : null), {kind: "rpolicy", id: "new"})}><Icon n="plus" s={12} />New policy</button>
          : seg.t === "__pairs_old" ? <button className="btn primary" onClick={() => window.__ui.dialog(newPairDialog(), {kind: "cluster pair", id: "new"})}><Icon n="plus" s={12} />Pair clusters</button>
          : seg.t === "mpaths" ? <button className="btn primary" onClick={() => window.__ui.dialog(newMPathDialog(), {kind: "migration path", id: "new"})}><Icon n="plus" s={12} />New migration path</button>
          : seg.t === "appgroups" && parent ? <button className="btn primary" onClick={() => window.__ui.dialog(newAppGroupDialog(REG[parent.id] || {id: parent.id}), {kind: "application group", id: "new"})}><Icon n="plus" s={12} />Add application group</button>
          : seg.t === "rpolicies" ? <button className="btn primary" onClick={() => window.__ui.dialog(newRPolicyDialog(), {kind: "replication policy", id: "new"})}><Icon n="plus" s={12} />New policy</button>
          : seg.t === "policies" && parent ? <button className="btn primary" onClick={() => window.__ui.dialog(newBackupPolicyDialog({id: parent.id}), {kind: "backup policy", id: "new"})}><Icon n="plus" s={12} />New policy</button>
          : isPvc ? <>
              <select className="sel" value={xf.sc} onChange={e => setXf(x => Object.assign({}, x, {sc: e.target.value}))} title="Filter by storage class">
                <option value="">All storage classes</option>
                {scNames.map(n => <option key={n} value={n}>{n}</option>)}
              </select>
              <select className="sel" value={xf.ann} onChange={e => setXf(x => Object.assign({}, x, {ann: e.target.value}))} title="Filter by annotation">
                <option value="">Any annotation</option>
                {annKeys.map(n => <option key={n} value={n}>{n}</option>)}
              </select>
              {(xf.sc || xf.ann) && <button className="chip" onClick={() => setXf(XF0)}><Icon n="x" s={10} />clear</button>}
            </>
          : isBucket ? <>
              <input className="sel" list="bucket-tag-keys" style={{width: 170}} placeholder="tag key or key=value" value={xf.tag}
                onChange={e => setXf(x => Object.assign({}, x, {tag: e.target.value}))} title="Filter by S3 bucket tag" />
              <datalist id="bucket-tag-keys">{tagKeys.map(k => <option key={k} value={k} />)}</datalist>
              {regions.length > 1 && <select className="sel" value={xf.region} onChange={e => setXf(x => Object.assign({}, x, {region: e.target.value}))} title="Filter by region">
                <option value="">All regions</option>{regions.map(r => <option key={r} value={r}>{r}</option>)}</select>}
              <select className="sel" value={xf.feat} onChange={e => setXf(x => Object.assign({}, x, {feat: e.target.value}))} title="Filter by bucket configuration">
                <option value="">Any configuration</option>
                <option value="versioned">Versioned</option><option value="locked">Object lock</option>
                <option value="encrypted">Encrypted</option><option value="public">Public</option>
                <option value="replicated">Replicated</option><option value="unreplicated">Not replicated</option>
                <option value="lifecycle">Has lifecycle rules</option>
              </select>
              {(xf.tag || xf.region || xf.feat) && <button className="chip" onClick={() => setXf(XF0)}><Icon n="x" s={10} />clear</button>}
              {parent && <button className="btn primary" onClick={() => window.__ui.dialog(newBucketDialog(REG[parent.id] || {id: parent.id, name: "cluster", objectStorage: {}}), {kind: "bucket", id: "new"})}><Icon n="plus" s={12} />New bucket</button>}
            </>
          : seg.t === "migrations" && parent && parent.t === "cluster" ? <button className="btn primary" onClick={() => window.__ui.dialog(newMigrationDialog(REG[parent.id] || {id: parent.id}), {kind: "migration", id: "new"})}><Icon n="move" s={12} />New migration</button>
          : seg.t === "cgroups" && parent ? <button className="btn primary" onClick={() => window.__ui.dialog(newCgroupDialog({id: parent.id}), {kind: "consistency group", id: "new"})}><Icon n="plus" s={12} />New group</button>
          : seg.t === "cgsnapshots" && parent ? <button className="btn primary" onClick={() => window.__ui.dialog(ACTIONS.cgroup(REG[parent.id] || {id: parent.id, name: "group", counts: {}})[0].dialog, {kind: "group snapshot", id: "new"})}><Icon n="camera" s={12} />Take snapshot</button>
          : seg.t === "hosts" && candidates.length ? <>
              <button className="chip" onClick={() => setSel(sel.length === candidates.length ? [] : candidates.map(c => c.id))}>
                {sel.length === candidates.length ? "Clear" : `Select all ${candidates.length}`}</button>
              <button className="btn primary" disabled={!sel.length} onClick={prepare}><Icon n="plus" s={12} />Prepare {sel.length || ""} node{sel.length === 1 ? "" : "s"}</button>
            </> : null)} />
      <div className="scroll">
        {!loading && candidates.length > 0 && (
          <div className="banner" style={{color: "var(--accent)", background: "var(--accent-soft)", borderColor: "var(--accent-line)"}}>
            <Icon n="host" s={15} /><span><b>{candidates.length} Kubernetes worker node(s) are not prepared.</b> Select the ones that should become storage hosts — an inspection pod collects their NUMA topology, devices and NICs before you configure them.</span></div>
        )}
        {!loading && bad > 0 && activeSort === "health" && !q && !filters.length && (
          <div className="banner"><Icon n="alert" s={15} /><span><b>{bad} of {items.length} need attention.</b> Sorted so non-healthy objects come first.</span></div>
        )}
        {loading ? <div className="grid">{Array.from({length: 8}).map((_, i) => <div className="skel" key={i}></div>)}</div>
          : items.length === 0 ? (
            <div className="empty"><Icon n={LAYER_META[seg.t].icon} s={24} /><b>No {kindPlural(cfg.kind)} yet</b>
              <span>The API returned an empty collection for this scope.</span>
              {seg.t === "deployconfigs" && parent && parent.t === "k8sc" && <button className="btn primary" style={{marginTop: 8}} onClick={() => nav.deployWizard(parent.id)}><Icon n="plus" s={12} />Deploy a cluster</button>}</div>
          ) : filtered.length === 0 ? (
            <div className="empty"><Icon n="search" s={22} /><b>No {kindPlural(cfg.kind)} match</b>
              <span>Adjust the search or clear the status filters.</span>
              <button className="chip" style={{marginTop: 6}} onClick={() => {setQ(""); setFilters([]);}}>Reset filters</button></div>
          ) : <div className="grid">{filtered.map(o => <T key={o.id} {...{[tk]: o, nav, select}} />)}</div>}
      </div>
    </>
  );
}

function DetailView({seg, nav, rev, up, upLabel}) {
  const {data, loading, error, reload} = useResource(seg.t + "|" + seg.id + "|" + rev, () => GETTER[seg.t](seg.id), 6000);
  if (error) return <div className="scroll"><ErrorState error={error} onRetry={reload} kind={seg.t} onUp={up} upLabel={upLabel} /></div>;
  if (loading || !data) return <div className="scroll"><div className="dhead"><div className="skel" style={{height: 26, width: 220}}></div></div>
    <div className="stats">{Array.from({length: 6}).map((_, i) => <div className="skel" key={i} style={{height: 62}}></div>)}</div>
    <div className="dcols"><div className="skel" style={{height: 300}}></div><div className="skel" style={{height: 300}}></div></div></div>;
  return <div className="scroll" style={{paddingTop: 2}}><Detail obj={data} nav={nav} /></div>;
}

function MockPanel() {
  const [open, setOpen] = useState(false);
  const [, f] = useState(0);
  const M = window.SB_MOCK;
  const set = (k, v) => { M[k] = v; f(n => n + 1); };
  const Row = ({label, on, onClick}) => <button className="menu-item" onClick={onClick}><span style={{flex: 1}}>{label}</span><span className="badge" style={on ? {color: "var(--accent)", borderColor: "var(--accent-line)"} : null}>{on ? "on" : "off"}</span></button>;
  return (
    <div className="switcher">
      <button className="swbtn" onClick={() => setOpen(!open)} title="Mock API controls"><Dot c="var(--warn)" />mock api<Icon n="chevd" s={9} /></button>
      {open && <>
        <div style={{position: "fixed", inset: 0, zIndex: 50}} onClick={() => setOpen(false)}></div>
        <div className="menu" style={{right: 0, left: "auto"}}>
          <div className="menu-lbl">Fixture backend · {M.requests} requests served</div>
          <Row label="Slow network (1.5–3 s)" on={M.latency[1] > 1000} onClick={() => set("latency", M.latency[1] > 1000 ? [140, 380] : [1500, 3000])} />
          <Row label="Kubernetes API offline" on={M.offline} onClick={() => set("offline", !M.offline)} />
          <Row label="Empty collections" on={M.forceEmpty} onClick={() => set("forceEmpty", !M.forceEmpty)} />
          <Row label="Random 503s (20%)" on={M.failRate > 0} onClick={() => set("failRate", M.failRate ? 0 : .2)} />
          <button className="menu-item" onClick={() => {set("failNext", true); setOpen(false);}}><span style={{flex: 1}}>Fail the next request</span><Icon n="alert" s={12} /></button>
          <div className="menu-lbl" style={{borderTop: "1px solid var(--line)", marginTop: 4, paddingTop: 8}}>Base URL</div>
          <div className="menu-item mono" style={{color: "var(--dim)", fontSize: 11}}>{API}</div>
        </div>
      </>}
    </div>
  );
}

class ViewBoundary extends React.Component {
  constructor(p) { super(p); this.state = {err: null}; }
  static getDerivedStateFromError(err) { return {err}; }
  componentDidUpdate(prev) { if (prev.routeKey !== this.props.routeKey && this.state.err) this.setState({err: null}); }
  render() {
    if (!this.state.err) return this.props.children;
    return (
      <div className="scroll"><div className="empty">
        <Icon n="alert" s={24} c="var(--bad)" />
        <b style={{color: "var(--text)"}}>This view failed to render</b>
        <span style={{maxWidth: 460}}>{String(this.state.err.message || this.state.err)}</span>
        <button className="chip" style={{marginTop: 8}} onClick={this.props.onReset}>Back to {DR_ONLY ? "disaster recovery" : "clusters"}</button>
      </div></div>
    );
  }
}

function App() {
  // The URL decides the view when it names one; the stored path restores the
  // last view when it does not (a bare URL, a bookmark from before).
  const [storedPath, storePath] = useLocal(DR_ONLY ? "sb.drpath" : "sb.path", ROOT_PATH);
  const [rawPath, setRawPath] = useState(() => pathOfHash(window.location.hash) || storedPath);
  const setPath = useCallback(p => { setRawPath(p); storePath(p); }, [storePath]);
  // a stored path may name a layer that no longer exists (renamed kinds) — fall back to the root;
  // in DR-only mode anything outside the DR section is unreachable
  const path = useMemo(() => {
    const ok = Array.isArray(rawPath) && rawPath.length && rawPath.every(s => LAYER_META[s.t])
      && (!DR_ONLY || (rawPath[0].t === "logs" && rawPath.length === 1) || (rawPath[0].t === "dr" && !rawPath.some(s => STORAGE_DR_LAYERS.includes(s.t))));
    if (!ok) return ROOT_PATH;
    // a managed site's storage lives under Clusters, never under DR (an older
    // stored path still names it below the DR section)
    const sd = rawPath.findIndex(s => s.t === "sitedeploys");
    return sd >= 0 && !DR_ONLY ? [{t: "clusters"}, ...rawPath.slice(sd)] : rawPath;
  }, [rawPath]);
  const [theme, setTheme] = useLocal("sb.theme", "light");
  const [density, setDensity] = useLocal("sb.density", "340px");
  const [sort, setSort] = useLocal("sb.sort", "health");
  const [q, setQ] = useState("");
  const [filters, setFilters] = useState([]);
  const [menu, setMenu] = useState(false);
  const [toast, setToast] = useState(null);
  const [clusters, setClusters] = useState([]);
  const [alertCount, setAlertCount] = useState(0);
  const [rev, setRev] = useState(0);
  const [, force] = useState(0);

  useEffect(() => { document.documentElement.setAttribute("data-theme", theme); }, [theme]);
  useEffect(() => { document.documentElement.style.setProperty("--grid", density); }, [density]);
  useEffect(() => {
    window.__toast = m => { setToast(m); setTimeout(() => setToast(null), 2200); };
    window.__refresh = () => setRev(r => r + 1);
    window.__removed = obj => {
      const p = pathRef.current, last = p[p.length - 1];
      delete REG[obj.id];
      if (last && last.id === obj.id && p.length > 1) setPath(p.slice(0, -1));
      setRev(r => r + 1);
    };
  }, []);
  useEffect(() => { document.title = DR_ONLY ? "simplyblock DR Console" : "simplyblock Control Center"; }, []);
  // The storage warm-ups (clusters, zones, alerts) all need the operator API,
  // which a DR-only hub does not have.
  useEffect(() => { if (!DR_ONLY) api.clusters().then(setClusters).catch(() => {}); }, [rev]);
  // zones are a small, cluster-independent collection; warm the registry once so
  // every regName(zoneId) call zone can label them without its own fetch
  useEffect(() => { if (!DR_ONLY) api.zones().then(() => force(n => n + 1)).catch(() => {}); }, [rev]);
  useEffect(() => {
    if (DR_ONLY) return;
    const load = () => api.allAlerts().then(as => setAlertCount(as.filter(a => a.severity === "critical" && !a.silenced).length)).catch(() => {});
    load();
    const i = setInterval(load, 15000);
    return () => clearInterval(i);
  }, [rev]);

  const acc = useAccess();
  useEffect(() => {
    acc.load();
    // the fixture switcher changes identity in place; everything re-reads
    const h = () => { force(x => x + 1); setRev(r => r + 1); };
    window.addEventListener("sb:access", h); return () => window.removeEventListener("sb:access", h);
  }, []);
  const cur = path[path.length - 1];
  const viewKey = path.map(s => s.t + (s.id || "")).join("/");
  const pathRef = useRef(path); pathRef.current = path;
  // A navigation adds a history entry; the first render only names the entry
  // it landed on. Nothing is pushed when the URL already shows this path, which
  // is the case after Back, Forward, and an edited address.
  const pathHash = hashOfPath(path);
  const landed = useRef(false);
  useEffect(() => {
    const shown = pathOfHash(window.location.hash);
    if (shown && hashOfPath(shown) === pathHash) { landed.current = true; return; }
    const url = window.location.pathname + window.location.search + pathHash;
    try { window.history[landed.current ? "pushState" : "replaceState"](null, "", url); } catch (e) {}
    landed.current = true;
  }, [pathHash]);
  useEffect(() => {
    const h = () => setPath(pathOfHash(window.location.hash) || ROOT_PATH);
    window.addEventListener("popstate", h);
    return () => window.removeEventListener("popstate", h);
  }, [setPath]);
  useEffect(() => { setQ(""); setFilters([]); }, [viewKey]);
  useEffect(() => {
    const missing = path.filter(s => s.id && !REG[s.id]);
    if (missing.length) Promise.all(missing.map(s => resolve(s.t, s.id))).then(() => force(n => n + 1));
  }, [viewKey]);

  const go = useCallback(p => { setPath(p); setMenu(false); }, [setPath]);
  const nav = useMemo(() => ({
    detail: o => go(detailPath(o)),
    layer: (o, l) => go([...detailPath(o), {t: l}]),
    layerRef: (cid, l) => go([...pC(cid), {t: l}]),
    openCluster: cid => go(pC(cid)),
    alerts: p => go([Object.assign({t: "alerts"}, p ? {p} : {})]),
    dashboard: p => go([Object.assign({t: "clusters"}, p ? {p} : {})]),
    sites: () => go([{t: "clusters"}, {t: "sites"}]),
    openSite: name => go([{t: "clusters"}, {t: "sites"}, {t: "site", id: name}]),
    access: () => go([{t: "access"}]),
    // the operations monitor; a filter rides on the segment
    monitor: p => go(p && p.cluster ? [...pC(p.cluster), Object.assign({t: "monitor"}, {p})] : [Object.assign({t: "monitor"}, p ? {p} : {})]),
    openWork: (cid, key) => go(cid ? [...pC(cid), {t: "monitor"}, {t: "work", id: key}] : [{t: "monitor"}, {t: "work", id: key}]),
    // any custom resource, as a child of wherever the user is
    openCR: ref => go([...pathRef.current.filter(s => s.t !== "cr"), {t: "cr", id: objKey(ref.ctx, ref.ns, ref.kind, ref.name)}]),
    openHost: (cid, hid) => go(pH(cid, hid)),
    openNode: (cid, nid) => go(pN(cid, nid)),
    openDevice: (cid, nid, did) => go(pD(cid, nid, did)),
    openPool: (cid, pid) => go(pP(cid, pid)),
    openVolume: (cid, pid, vid) => go(pV(cid, pid, vid)),
    openPair: id => go(pPair(id)),
    openRPolicy: id => go(pRPol(id)),
    openPolicy: (cid, id) => go([...pC(cid), {t: "policies"}, {t: "policy", id}]),
    openZone: id => go(pZone(id)),
    openK8s: id => go(pK(id)),
    openPlan: id => go(pPPlan(id)),
    openPath: id => go(pDRPath(id)),
    // the plan and the application both name sites and methods as strings, the
    // way the CRs do, so the console resolves the name to its object
    openPairByName: name => api.pairs().then(ps => {
      const p = ps.find(x => x.name === name); if (p) go(pPair(p.id));
    }).catch(() => {}),
    openRPolicyByName: name => api.allRPolicies().then(ps => {
      const p = ps.find(x => x.name === name); if (p) go(pRPol(p.id));
    }).catch(() => {}),
    openSlotByName: name => api.slots().then(ss => {
      const s = ss.find(x => x.name === name); if (s) go(pSlot(s.id));
    }).catch(() => {}),
    openClusterByName: name => api.clusters().then(cs => {
      const c = cs.find(x => x.name === name); if (c) go(pC(c.id));
    }).catch(() => {}),
    openPvcByName: name => api.pvcs().then(ps => {
      const p = ps.find(x => x.name === name); if (p) go(detailPath(p));
    }).catch(() => {}),
    openPlanByName: name => drhub.plans().then(ps => {
      const p = ps.find(x => x.name === name); if (p) go(pPPlan(p.id));
    }).catch(() => {}),
    openPathByName: name => drhub.paths().then(ps => {
      const p = ps.find(x => x.name === name); if (p) go(pDRPath(p.id));
    }).catch(() => {}),
    openAppByName: (name, ns) => drhub.apps().then(as => {
      const a = as.find(x => x.name === name && (!ns || x.namespace === ns)); if (a) go(pPApp(a.id));
    }).catch(() => {}),
    openProtectedApp: id => go(pPApp(id)),
    openBucket: id => (REG[id] ? Promise.resolve(REG[id]) : api.bucket(id)).then(x => go(pBucket(x.clusterId, x.id))).catch(() => {}),
    openPvc: id => (REG[id] ? Promise.resolve(REG[id]) : api.pvc(id)).then(x => go(pPvc(x.k8sClusterId, x.id))).catch(() => {}),
    openStorageClass: id => (REG[id] ? Promise.resolve(REG[id]) : api.storageClass(id)).then(x => go(pSc(x.k8sClusterId, x.id))).catch(() => {}),
    openVolumeById: id => (REG[id] ? Promise.resolve(REG[id]) : api.volume(id)).then(v => go(pV(v.clusterId, v.poolId, v.id))).catch(() => {}),
    k8s: () => go([{t: "k8s"}]),
    openCgroup: gid => (REG[gid] ? Promise.resolve(REG[gid]) : api.cgroup(gid)).then(g => go(pCg(g.clusterId, g.id))).catch(() => {}),
    drLayer: l => go([{t: "dr"}, {t: l}]),
    siteStorage: () => go([{t: "clusters"}, {t: "sitedeploys"}]),
    // the log explorer on a query (LogsView reads it from the URL)
    logs: params => {
      const f = Object.assign({}, DEFAULT_LOG_FILTER, params || {});
      if (params && (params.from || params.to)) f.range = "";
      // its own history entry, unless the explorer is open already and only
      // takes a new query
      const open = pathRef.current.length === 1 && pathRef.current[0].t === "logs";
      try { window.history[open ? "replaceState" : "pushState"](null, "", window.location.pathname + window.location.search + hashOfFilter(f)); } catch (e) {}
      // an open explorer takes the new query; a closed one reads it from the URL
      try { window.dispatchEvent(new CustomEvent("sb-logs-query", {detail: f})); } catch (e) {}
      go([{t: "logs"}]);
    },
    openMPath: id => go(pMp(id)),
    openAppGroup: (pid, id) => go(pAg(pid, id)),
    zones: () => go([{t: "dr"}, {t: "zones"}]),
    dr: () => go([{t: "dr"}]),
    quickProtect: () => go([{t: "dr"}, {t: "quickprotect"}]),
    connectCluster: () => go([{t: "dr"}, {t: "connectcluster"}]),
    rejoin: () => go([{t: "dr"}, {t: "rejoin"}]),
    cp: () => go([{t: "cp"}]),
    openSnapshot: (cid, sid) => (REG[sid] ? Promise.resolve(REG[sid]) : api.snapshot(sid)).then(s => go(detailPath(s))).catch(() => {}),
    hostNodes: h => go([...pH(h.clusterId, h.id), {t: "nodes"}]),
    discovery: kid => go([...pK(kid), {t: "discovery"}]),
    deployWizard: kid => go([...pK(kid), {t: "deploywizard"}]),
    deployConfig: (kid, id) => go(pDep(kid, id)),
    k8sDetail: kid => go(pK(kid)),
    root: () => go(ROOT_PATH)
  }), [go]);
  // entry points in other files (panels, DR runs) open the log explorer through it
  window.__nav = nav;

  useEffect(() => {
    const h = e => {
      if (/^(INPUT|SELECT|TEXTAREA)$/.test(e.target.tagName)) return;
      if (e.key === "Escape") {
        if (window.__ui && window.__ui.isOpen()) { window.__ui.close(); return; }
        if (path.length > 1) go(path.slice(0, -1));
        return;
      }
      if (e.key === "/") { e.preventDefault(); const el = document.querySelector(".search input"); el && el.focus(); }
    };
    window.addEventListener("keydown", h); return () => window.removeEventListener("keydown", h);
  }, [path, go]);

  const ctxCluster = useMemo(() => { const s = path.find(x => x.t === "cluster"); return s ? REG[s.id] : null; }, [viewKey, clusters.length]);
  const parentSeg = path[path.length - 2];
  const apiHint = cur.id ? DETAIL_API[cur.t] : VIEWS[cur.t] ? VIEWS[cur.t].api(parentSeg || {})
    : cur.t === "aidisc" ? drcrd("discoverygraphs") + " · " + drcrd("discoveryruns", true)
    : cur.t === "proposals" ? drcrd("drproposals", true) : "—";
  const s0 = path[0] && path[0].t;
  const section = s0 === "dr" ? "dr" : s0 === "k8s" ? "k8s" : s0 === "cp" ? "cp" : s0 === "logs" ? "logs" : s0 === "monitor" ? "ops" : s0 === "alerts" ? "alerts" : "clusters";
  const drVisible = DR_ONLY || acc.canAnywhere("read", "drhub") || acc.canAnywhere("read", "drpolicy") || acc.canAnywhere("read", "replicationpolicy") || acc.canAnywhere("read", "application");
  const upOne = path.length > 1 ? () => go(path.slice(0, -1)) : null;
  const upLabel = path.length > 1 ? segLabel(path[path.length - 2]) : "";

  return (
    <div className="app">
      <div className="topbar">
        <a href="https://simplyblock.io" target="_blank" rel="noopener" style={{display: "flex", alignItems: "center"}} title="simplyblock">
          <img className="logo" src={(window.SB_CONFIG && window.SB_CONFIG.logoUrl) || "https://simplyblock.io/assets/images/Logo-white.svg"} alt="simplyblock"
            onError={e => { e.target.style.display = "none"; e.target.nextSibling.style.display = "block"; }} />
          <span className="logofb" style={{display: "none"}}>simplyblock</span>
        </a>
        <span className="prod">{DR_ONLY ? "DR Console" : "Control Center"}</span>
        {!DR_ONLY && <div className="sectionsw">
          <button className={section === "clusters" ? "on" : ""} onClick={() => nav.root()} title="Clusters"><Icon n="cluster" s={13} /><span className="swlabel">Clusters</span></button>
          {acc.canAnywhere("read", "k8scluster") && <button className={section === "k8s" ? "on" : ""} onClick={() => nav.k8s()} title="Kubernetes"><Icon n="k8s" s={13} /><span className="swlabel">Kubernetes</span></button>}
          {drVisible && <button className={section === "dr" ? "on" : ""} onClick={() => nav.dr()} title="Disaster recovery"><Icon n="shield" s={13} /><span className="swlabel">Disaster recovery</span></button>}
          {window.AlertsView && <button className={section === "alerts" ? "on" : ""} onClick={() => nav.alerts()} title="Alerts"><Icon n="bell" s={13} /><span className="swlabel">Alerts</span></button>}
          {window.MonitorView && <button className={section === "ops" ? "on" : ""} onClick={() => nav.monitor()} title="Tasks and operations"><Icon n="clock" s={13} /><span className="swlabel">Operations</span></button>}
          <button className={"sw-logs" + (section === "logs" ? " on" : "")} onClick={() => nav.logs()} title="Logs"><Icon n="list" s={13} /><span className="swlabel">Logs</span></button>
        </div>}
        {DR_ONLY && <div className="sectionsw">
          <button className="on" onClick={() => nav.dr()} title="Disaster recovery"><Icon n="shield" s={13} /><span className="swlabel">Disaster recovery</span></button>
          <button className={cur.t === "drconfig" ? "on" : ""} onClick={() => nav.drLayer("drconfig")} title="DR configuration"><Icon n="gauge" s={13} /><span className="swlabel">Configuration</span></button>
          <button className={"sw-logs" + (cur.t === "logs" ? " on" : "")} onClick={() => nav.logs()} title="Logs"><Icon n="list" s={13} /><span className="swlabel">Logs</span></button>
        </div>}
        {!DR_ONLY && section === "clusters" && <div className="switcher">
          <button className="swbtn" onClick={() => setMenu(!menu)}>
            {ctxCluster ? <><Dot c={STATUS_META[ctxCluster.status].c} />{ctxCluster.name}</> : <><Icon n="cluster" s={13} />All clusters</>}
            <Icon n="chevd" s={9} />
          </button>
          {menu && <>
            <div style={{position: "fixed", inset: 0, zIndex: 50}} onClick={() => setMenu(false)}></div>
            <div className="menu">
              <div className="menu-lbl">Managed clusters · {clusters.length}</div>
              <button className="menu-item" onClick={() => nav.root()}><Icon n="cluster" s={13} c="var(--dim)" />All clusters</button>
              {clusters.map(c => (
                <button key={c.id} className={"menu-item" + (ctxCluster && ctxCluster.id === c.id ? " on" : "")} onClick={() => nav.openCluster(c.id)}>
                  <Dot c={(STATUS_META[c.phase] || STATUS_META[c.status] || {}).c} /><span style={{flex: 1}}>{c.name}</span>
                  <span className="mono" style={{fontSize: 10, color: "var(--dim2)"}} title="context · metadata.namespace">{window.MULTI_CTX ? c.ctx + " · " : ""}{c.namespace}</span>
                </button>
              ))}
            </div>
          </>}
        </div>}
        <div className="spacer"></div>
        {window.SB_CONFIG.mock && <MockPanel />}
        {!DR_ONLY && window.ControlPlanePill && <ControlPlanePill nav={nav} />}
        {DR_ONLY && <span className="env"><span className="pulse"></span>dr-hub</span>}
        {!DR_ONLY && (window.AlertBell ? <AlertBell nav={nav} clusterId={(path.find(x => x.t === "cluster") || {}).id} /> : <button className="tbtn bellwrap" title={alertCount ? `${alertCount} critical alert(s)` : "No critical alerts"}
          onClick={() => { const s = path.find(x => x.t === "cluster"); if (s) nav.openCluster(s.id); else if (clusters.length) nav.openCluster(clusters.find(c => c.status === "degraded") ? clusters.find(c => c.status === "degraded").id : clusters[0].id); }}>
          <Icon n="bell" s={14} />{alertCount > 0 && <span className="bellbadge">{alertCount > 99 ? "99+" : alertCount}</span>}
        </button>)}
        {!DR_ONLY && window.OpsIndicator && <OpsIndicator nav={nav} />}
        <button className="tbtn" title="Toggle theme" onClick={() => setTheme(theme === "light" ? "dark" : "light")}><Icon n={theme === "light" ? "moon" : "sun"} s={14} /></button>
        <IdentityMenu here={cur.id ? REG[cur.id] : null} />
      </div>

      <div className="crumbbar">
        <div className="crumbs">
          {path.map((s, i) => {
            const last = i === path.length - 1;
            return (
              <React.Fragment key={i}>
                {i > 0 && <span className="csep"><Icon n="chev" s={12} sw={1.6} /></span>}
                <button className={"crumb" + (last ? " cur" : "")} onClick={() => !last && go(path.slice(0, i + 1))}>
                  <span className="ic"><Icon n={LAYER_META[s.t].icon} s={13} /></span>{segLabel(s)}
                </button>
              </React.Fragment>
            );
          })}
        </div>
        <span className="apihint" title={apiHint}>{apiHint}</span>
      </div>

      {!acc.state.ready ? <div className="scroll"><div className="lmsg">Resolving your access…</div></div> :
      <ViewBoundary routeKey={viewKey} onReset={() => nav.root()}>
      {cur.t === "site"
        ? <FleetSiteDetail key={viewKey} seg={cur} nav={nav} rev={rev} />
        : cur.t === "sites"
        ? <SitesView key={viewKey} nav={nav} rev={rev} />
        : cur.t === "access"
        ? <div className="scroll" key={viewKey}><div className="dhead"><div style={{flex: 1, minWidth: 0}}><h1>Access</h1><div className="mdesc" style={{marginTop: 4}}>Roles, grants, and effective access of this console's users.</div></div></div><AccessView nav={nav} /></div>
        : cur.t === "clusters" && path.length === 1 && !DR_ONLY && window.DashboardView
        ? <DashboardView key={viewKey} seg={cur} nav={nav} rev={rev} />
        : cur.t === "cr"
        ? <CRView key={viewKey} seg={cur} nav={nav} />
        : cur.t === "alerts"
        ? <AlertsView key={viewKey} seg={cur} nav={nav} />
        : cur.t === "work"
        ? <WorkItemDetail key={viewKey} seg={cur} nav={nav} />
        : cur.t === "monitor"
        ? <MonitorView key={viewKey} seg={cur} nav={nav} scope={path.find(x => x.t === "cluster")} />
        : cur.id
        ? <DetailView key={viewKey} seg={cur} nav={nav} rev={rev} up={upOne} upLabel={upLabel} />
        : cur.t === "dr"
        ? <DrHubHome key={viewKey} nav={nav} />
        : cur.t === "aidisc"
        ? <DiscoveryHome key={viewKey} nav={nav} />
        : cur.t === "proposals"
        ? <ProposalsView key={viewKey} nav={nav} />
        : cur.t === "drconfig"
        ? <DRConfigView key={viewKey} nav={nav} />
        : cur.t === "quickprotect"
        ? <QuickProtectPage key={viewKey} nav={nav} />
        : cur.t === "connectcluster"
        ? <ConnectClusterPage key={viewKey} nav={nav} />
        : cur.t === "rejoin"
        ? <RejoinPage key={viewKey} nav={nav} />
        : cur.t === "cp"
        ? <ControlPlaneView key={viewKey} nav={nav} />
        : cur.t === "logs"
        ? <LogsView key={viewKey} nav={nav} />
        : cur.t === "discovery"
        ? <DiscoveryView key={viewKey} kid={(path.find(x => x.t === "k8sc") || {}).id} nav={nav} />
        : cur.t === "deploywizard"
        ? <DeployWizard key={viewKey} kid={(path.find(x => x.t === "k8sc") || {}).id} nav={nav} />
        : <OverviewView key={viewKey} seg={cur} parent={parentSeg} nav={nav} rev={rev} up={upOne} upLabel={upLabel}
            prefs={{q, setQ, sort, setSort, filters, setFilters, density, setDensity}} />}
      </ViewBoundary>}
      <UiLayer routeKey={viewKey} />
      {toast && <div className="toast">{toast}</div>}
    </div>
  );
}

// panels.jsx, deploy.jsx and rbac-admin.jsx render ErrorState too; each file is
// its own scope, so without this any error on those screens threw a
// ReferenceError and the whole view failed to render
Object.assign(window, {ErrorState});

ReactDOM.createRoot(document.getElementById("root")).render(<App />);

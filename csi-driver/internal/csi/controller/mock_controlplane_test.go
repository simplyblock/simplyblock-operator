// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	sanityClusterID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	sanityPoolName  = "test-pool"
	sanityPoolUUID  = "11111111-1111-1111-1111-111111111111"
	sanitySecret    = "test-secret"
)

type mockVolume struct {
	UUID    string
	Name    string
	Size    int64
	Status  string // defaults to "online" when empty
	GroupID string // consistency group id, "" for a non-member

	// HostID is the storage node the volume is on: the host_id its create
	// asked for, or its source's for a clone. GET serves it as
	// storage_node_id.
	HostID string

	// NDCS is the data chunk count GET serves, omitted when zero.
	NDCS int

	// RestrictsHosts makes connect refuse a request without a host NQN.
	RestrictsHosts bool

	// ReplicationPolicyID is the policy this volume currently follows, ""
	// when none. Set by a PUT carrying replication_policy_id (a string
	// attaches, an explicit JSON null detaches; the key's absence, as an
	// ordinary resize PUT sends, leaves it untouched).
	ReplicationPolicyID string
}

// status returns the volume's reported status, defaulting to `online`.
func (v *mockVolume) status() string {
	if v.Status == "" {
		return "online"
	}
	return v.Status
}

type mockSnapshot struct {
	UUID      string
	Name      string
	VolUUID   string
	Size      int64
	CreatedAt string
}

type mockSBCLI struct {
	srv       *httptest.Server
	mu        sync.Mutex
	volumes   map[string]*mockVolume
	snapshots map[string]*mockSnapshot
	groups    map[string]*mockGroup

	// replicatedFailovers records each fail-over of another control plane's
	// group from the copies here, as "<this cluster>/<source cluster>/<group>";
	// replicatedFailoverStatus, when non-zero, is the status it answers.
	replicatedFailovers      []string
	replicatedFailoverStatus int

	// failCreateOnce, when true, makes the next createVolume call respond with
	// HTTP 500 without persisting the lvol. This mimics the control plane
	// failing volume creation: the lvol never comes into existence, yet a
	// broken PersistentVolume can be left dangling on the Kubernetes side.
	failCreateOnce bool

	// snapshotCreateStatus, when non-zero, makes every snapshot POST respond
	// with this HTTP status without persisting. Used to model permanent
	// control-plane errors (e.g., HTTP 400) during snapshot creation.
	snapshotCreateStatus int

	// relationshipReads counts the relationship lookups, and lastCloneSource
	// is the volume the last clone was taken from.
	relationshipReads int
	lastCloneSource   string

	// snapshotCreatePersistThenFail, when true, makes the next snapshot POST
	// persist the snapshot but respond HTTP 500: the ambiguous timeout where the
	// control plane created the snapshot but the client never saw success.
	snapshotCreatePersistThenFail bool

	// strictSnapshotNameConflict makes the snapshot POST return HTTP 409 for any
	// existing snapshot that shares the requested name, regardless of its source
	// volume, the non-idempotent behavior the real web API exhibits under load.
	strictSnapshotNameConflict bool

	// allowDuplicateNames disables the create-volume name-conflict check, modeling
	// a control plane that does NOT enforce volume-name uniqueness. Under this
	// mode a driver that relies on the control plane for idempotency leaks a new
	// volume on every retry.
	allowDuplicateNames bool

	// failGetVolume makes GET .../volumes/{id}/ respond with HTTP 500. The
	// controller's publishVolume step is a GET, so this fails CreateVolume
	// *after* the volume has already been created.
	failGetVolume bool

	// failIf, when set, is consulted on every request before its handler runs.
	// returning true makes the mock respond HTTP 500 without running the handler.
	// It lets a test fail every API except a chosen one, a future-proof way to
	// assert an RPC performs no ordering-sensitive call (e.g., that CreateSnapshot
	// creates the snapshot only after every other API call has succeeded).
	failIf func(r *http.Request) bool

	// createVolumeBodies records the raw JSON body of every createVolume POST, in
	// order. It lets a test assert what the driver actually put on the wire rather
	// than only what the mock happens to decode. Placement is the motivating case:
	// host_id is not part of the mock's own bookkeeping, but whether it is sent is
	// exactly the behavior under test.
	createVolumeBodies [][]byte

	// volumeNDCS is the data chunk count of every volume created from here on,
	// and clusterNDCS what the cluster itself reports.
	volumeNDCS, clusterNDCS int

	// injectStatus, when set, is consulted before each handler. A non-zero return
	// makes the mock respond with that HTTP status without running the handler.
	// It lets a test drive an RPC through every control-plane response and assert
	// the resulting gRPC code.
	injectStatus func(r *http.Request) int
	// injectBody, when set, is the body an injected status is served with, in
	// place of a plain detail string.
	injectBody any

	// replicationStatus, keyed by volume id, is the raw JSON body GET
	// .../replication/status serves for that volume. A test sets it directly
	// rather than the mock deriving it, since the derivation itself
	// (get_replication_info) is sbcli's, already covered there; this mock
	// only has to prove the driver maps whatever shape the endpoint returns.
	replicationStatus map[string]map[string]any

	// replicationRelationship, keyed by volume id (either side of the
	// pairing), is the raw JSON body GET .../replication/ serves for that
	// volume. Absent means no relationship exists yet (404, matching
	// sbcli's get_relationship returning None for a volume never enabled for
	// replication) -- this look-up deliberately does not require the id to
	// exist in m.volumes, matching the real backend, whose relationship
	// records outlive a deleted source volume.
	replicationRelationship map[string]map[string]any

	// replicationPUTStatus, when set, makes every PUT carrying
	// replication_policy_id respond with this HTTP status instead of the
	// normal idempotent update, modeling a backend refusal (e.g., a policy
	// that is not active) or a transient failure.
	replicationPUTStatus int

	// failoverStatus, when set, is the HTTP status POST .../failover answers
	// with instead of its default success (204) -- modeling the planned
	// gate's 409 (demote still converging) and 412 (no demote requested).
	failoverStatus int
	// lastFailoverQuery captures the raw query string of the last failover
	// call, so a test can assert the driver actually sent planned=true/false
	// rather than only checking the resulting gRPC code.
	lastFailoverQuery string
	// lastFailoverVolumeID captures which volume's path the last failover
	// call landed on, so a test can assert a relationship-resolved call
	// reached the TARGET volume rather than the one it was originally given.
	lastFailoverVolumeID string

	// demoteStatus, when set, is the HTTP status POST .../demote answers with
	// instead of its default success (204). 202 models "still converging."
	demoteStatus int
	// lastDemoteVolumeID captures which volume's path the last demote call
	// landed on, so a test can assert a relationship-resolved call reached
	// the TARGET volume rather than the one it was originally given.
	lastDemoteVolumeID string

	// failbackStatus, when set, is the HTTP status POST .../failback answers
	// with instead of its default success (204).
	failbackStatus int
	// lastFailbackBody captures the raw JSON body of the last failback call.
	lastFailbackBody []byte
	// lastFailbackVolumeID captures which volume's path the last failback
	// call landed on, so a test can assert the relationship resolution
	// redirected it -- the same capture handleFailover keeps for promote.
	lastFailbackVolumeID string

	// groupResolution, keyed by group id, is the body GET
	// .../consistency-groups/{id}/replication/resolution serves. Absent means
	// a control plane that predates the endpoint (a route-level 404), so the
	// driver keeps its pre-resolution behavior.
	groupResolution map[string]map[string]any

	// replicatedGroupResolution, keyed by "<source cluster>/<group>", is the
	// body GET .../replication/replicated-groups/{source}/{group}/resolution
	// serves: another control plane's group, failed over here. Absent means
	// no fail-over here, which sbcli answers with an empty active group.
	replicatedGroupResolution map[string]map[string]any
}

func newMockSBCLI() *mockSBCLI {
	m := &mockSBCLI{
		volumes:                 make(map[string]*mockVolume),
		snapshots:               make(map[string]*mockSnapshot),
		groups:                  make(map[string]*mockGroup),
		replicationStatus:       make(map[string]map[string]any),
		replicationRelationship: make(map[string]map[string]any),
		groupResolution:         make(map[string]map[string]any),

		replicatedGroupResolution: make(map[string]map[string]any),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/clusters/{clusterID}/", m.locked(m.handleGetCluster))
	mux.HandleFunc("GET /api/v2/clusters/{clusterID}/storage-pools/", m.locked(m.handleListPools))
	mux.HandleFunc("GET /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/", m.locked(m.handleListVolumes))
	mux.HandleFunc("POST /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/", m.locked(m.createVolume))
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/",
		m.locked(m.handleGetVolume),
	)
	mux.HandleFunc(
		"DELETE /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/",
		m.locked(m.handleDeleteVolume),
	)
	mux.HandleFunc(
		"PUT /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/",
		m.locked(m.handleResizeVolume),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/replication/status",
		m.locked(m.handleReplicationStatus),
	)
	mux.HandleFunc(
		// Cluster-scoped, not pool-scoped: GetVolumeReplicationRelationship
		// must stay resolvable by source id after the source volume itself is
		// deleted, which the pool-scoped route (requiring the volume to still
		// exist) cannot do -- see TestClientGetVolumeReplicationRelationship
		// in atlas-lib/controlplane for the live-confirmed reason.
		"GET /api/v2/clusters/{clusterID}/replication/relationships/{volumeID}",
		m.locked(m.handleReplicationRelationship),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/replication/failover",
		m.locked(m.handleFailover),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/replication/demote",
		m.locked(m.handleDemote),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/replication/failback",
		m.locked(m.handleFailback),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/connect",
		m.locked(m.handleVolumeConnect),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/snapshots",
		m.locked(m.handleCreateSnapshot),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/storage-pools/{poolID}/volumes/{volumeID}/clone",
		m.locked(m.handleCloneVolume),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/storage-pools/{poolID}/snapshots/",
		m.locked(m.handleListSnapshots),
	)
	mux.HandleFunc(
		"DELETE /api/v2/clusters/{clusterID}/storage-pools/{poolID}/snapshots/{snapshotID}/",
		m.locked(m.handleDeleteSnapshot),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/consistency-groups/{$}",
		m.locked(m.handleListGroups),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/members",
		m.locked(m.handleGroupMembers),
	)
	mux.HandleFunc(
		"PUT /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/replication",
		m.locked(m.handleConfigureGroupReplication),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/replication/failover",
		m.locked(m.handleGroupFailover),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/replication/replicated-groups/{sourceClusterID}/{groupID}/failover",
		m.locked(m.handleReplicatedGroupFailover),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/replication/demote",
		m.locked(m.handleGroupDemote),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/replication/failback",
		m.locked(m.handleGroupFailback),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/replication/status",
		m.locked(m.handleGroupReplicationStatus),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/replication/resolution",
		m.locked(m.handleGroupResolution),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/replication/replicated-groups/{sourceClusterID}/{groupID}/resolution",
		m.locked(m.handleReplicatedGroupResolution),
	)
	mux.HandleFunc(
		"POST /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/snapshots",
		m.locked(m.handleTakeGroupSnapshot),
	)
	mux.HandleFunc(
		"GET /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/snapshots/{seq}",
		m.locked(m.handleGetGroupGeneration),
	)
	mux.HandleFunc(
		"DELETE /api/v2/clusters/{clusterID}/consistency-groups/{groupID}/snapshots/{seq}",
		m.locked(m.handleDeleteGroupGeneration),
	)

	m.srv = httptest.NewServer(mux)
	return m
}

func (m *mockSBCLI) URL() string { return m.srv.URL }
func (m *mockSBCLI) Close()      { m.srv.Close() }

// locked wraps a handler so it holds the mock's mutex for the duration of the call.
func (m *mockSBCLI) locked(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.failIf != nil && m.failIf(r) {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "injected failure"})
			return
		}
		if m.injectStatus != nil {
			if code := m.injectStatus(r); code != 0 {
				var body any = map[string]string{"detail": "injected status"}
				if m.injectBody != nil {
					body = m.injectBody
				}
				writeJSON(w, code, body)
				return
			}
		}
		h(w, r)
	}
}

// writeJSON writes a JSON-encoded value with the given status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// lookupVolume returns the volume or writes a 404 and returns nil.
func (m *mockSBCLI) lookupVolume(w http.ResponseWriter, volumeID string) *mockVolume {
	volume := m.volumes[volumeID]
	if volume == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "LVol " + volumeID + " not found"})
	}
	return volume
}

// lookupSnapshot returns the snapshot or writes a 404 and returns nil.
func (m *mockSBCLI) lookupSnapshot(w http.ResponseWriter, snapshotID string) *mockSnapshot {
	snapshot := m.snapshots[snapshotID]
	if snapshot == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "snapshot " + snapshotID + " not found"})
	}
	return snapshot
}

func (m *mockSBCLI) handleGetCluster(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id": sanityClusterID, "status": "active", "distr_ndcs": m.clusterNDCS,
	})
}

func (m *mockSBCLI) handleListPools(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []map[string]any{{
		"name": sanityPoolName, "id": sanityPoolUUID, "cluster_id": sanityClusterID,
		"max_size": 0, "capacity": map[string]any{}, "max_r_mbytes": 0, "max_rw_iops": 0,
		"max_rw_mbytes": 0, "max_w_mbytes": 0, "volume_max_size": 0, "status": "active",
	}})
}

func (m *mockSBCLI) handleListVolumes(w http.ResponseWriter, _ *http.Request) {
	list := make([]map[string]any, 0, len(m.volumes))
	for _, volume := range m.volumes {
		list = append(list, map[string]any{
			"id": volume.UUID, "name": volume.Name, "size": volume.Size, "status": volume.status(),
		})
	}
	writeJSON(w, http.StatusOK, list)
}

func (m *mockSBCLI) handleGetVolume(w http.ResponseWriter, r *http.Request) {
	if m.failGetVolume {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "get volume failed"})
		return
	}
	volume := m.lookupVolume(w, r.PathValue("volumeID"))
	if volume == nil {
		return
	}
	body := map[string]any{
		"id": volume.UUID, "name": volume.Name, "size": volume.Size, "status": volume.status(),
		"group_id": volume.GroupID, "pool_name": sanityPoolName, "ns_id": 1,
		"nqn": "nqn.2023-02.io.simplyblock:" + sanityClusterID + ":lvol:" + volume.UUID,
	}
	// Only a volume placed on a named node reports one: the generated client
	// reads the field as a UUID and refuses an empty one.
	if volume.HostID != "" {
		body["storage_node_id"] = volume.HostID
	}
	if volume.NDCS != 0 {
		body["ndcs"] = volume.NDCS
	}
	writeJSON(w, http.StatusOK, body)
}

func (m *mockSBCLI) handleDeleteVolume(w http.ResponseWriter, r *http.Request) {
	volumeID := r.PathValue("volumeID")
	if m.lookupVolume(w, volumeID) == nil {
		return
	}
	delete(m.volumes, volumeID)
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockSBCLI) handleResizeVolume(w http.ResponseWriter, r *http.Request) {
	volume := m.lookupVolume(w, r.PathValue("volumeID"))
	if volume == nil {
		return
	}
	if m.replicationPUTStatus != 0 {
		writeJSON(w, m.replicationPUTStatus, map[string]string{"detail": "injected status"})
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)

	if sizeRaw, ok := fields["size"]; ok {
		var size int64
		if err := json.Unmarshal(sizeRaw, &size); err == nil && size > 0 {
			volume.Size = size
		}
	}
	// A key present with a JSON null attaches nothing (detach); a key present
	// with a string attaches that policy; the key's absence (an ordinary
	// resize PUT) leaves the volume's policy untouched -- omitted and null
	// are different requests, which is exactly the distinction this mock
	// exists to exercise.
	if policyRaw, ok := fields["replication_policy_id"]; ok {
		if string(policyRaw) == "null" {
			volume.ReplicationPolicyID = ""
		} else {
			var policyID string
			_ = json.Unmarshal(policyRaw, &policyID)
			volume.ReplicationPolicyID = policyID
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleReplicationStatus serves the typed steady-state status a test
// configured via replicationStatus, or a default "not_replicating" body for
// a volume nothing has configured -- the same "never a 404" contract P0-1
// promises for a volume that exists but never replicated.
func (m *mockSBCLI) handleReplicationStatus(w http.ResponseWriter, r *http.Request) {
	volumeID := r.PathValue("volumeID")
	if m.lookupVolume(w, volumeID) == nil {
		return
	}
	body, ok := m.replicationStatus[volumeID]
	if !ok {
		body = map[string]any{
			"role": "none", "state": "not_replicating",
			"outstanding_count": 0, "outstanding_bytes": 0,
			"failing_count": 0, "max_retry_reached": false, "resyncing": false,
		}
	}
	writeJSON(w, http.StatusOK, body)
}

func (m *mockSBCLI) handleReplicationRelationship(w http.ResponseWriter, r *http.Request) {
	volumeID := r.PathValue("volumeID")
	m.relationshipReads++
	body, ok := m.replicationRelationship[volumeID]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "Volume has no replication relationship"})
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func (m *mockSBCLI) handleFailover(w http.ResponseWriter, r *http.Request) {
	volumeID := r.PathValue("volumeID")
	if m.lookupVolume(w, volumeID) == nil {
		return
	}
	m.lastFailoverQuery = r.URL.RawQuery
	m.lastFailoverVolumeID = volumeID
	if m.failoverStatus != 0 {
		writeJSON(w, m.failoverStatus, map[string]string{"detail": "injected status"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockSBCLI) handleDemote(w http.ResponseWriter, r *http.Request) {
	volumeID := r.PathValue("volumeID")
	if m.lookupVolume(w, volumeID) == nil {
		return
	}
	m.lastDemoteVolumeID = volumeID
	if m.demoteStatus != 0 {
		writeJSON(w, m.demoteStatus, map[string]bool{"demoted": m.demoteStatus == http.StatusNoContent})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockSBCLI) handleFailback(w http.ResponseWriter, r *http.Request) {
	volumeID := r.PathValue("volumeID")
	if m.lookupVolume(w, volumeID) == nil {
		return
	}
	m.lastFailbackBody, _ = io.ReadAll(r.Body)
	m.lastFailbackVolumeID = volumeID
	if m.failbackStatus != 0 {
		writeJSON(w, m.failbackStatus, map[string]string{"detail": "injected status"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockSBCLI) handleVolumeConnect(w http.ResponseWriter, r *http.Request) {
	volumeID := r.PathValue("volumeID")
	volume := m.lookupVolume(w, volumeID)
	if volume == nil {
		return
	}
	if volume.RestrictsHosts && r.URL.Query().Get("host_nqn") == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"detail": "--host-nqn is required"})
		return
	}
	writeJSON(w, http.StatusOK, []map[string]any{{
		"nqn":             "nqn.2023-01.io.simplyblock:test:" + volumeID,
		"transport":       "tcp",
		"ip":              "127.0.0.1",
		"port":            4420,
		"ns_id":           1,
		"reconnect-delay": 10,
		"ctrl-loss-tmo":   60,
	}})
}

func (m *mockSBCLI) handleCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	volumeID := r.PathValue("volumeID")
	volume := m.lookupVolume(w, volumeID)
	if volume == nil {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	// Simulate a permanent control-plane rejection (e.g., HTTP 400) without
	// persisting anything.
	if m.snapshotCreateStatus != 0 {
		writeJSON(w, m.snapshotCreateStatus, map[string]string{"detail": "snapshot create rejected"})
		return
	}

	// Simulate an ambiguous timeout: persist the snapshot, then fail the response.
	if m.snapshotCreatePersistThenFail {
		m.snapshotCreatePersistThenFail = false
		id := uuid.New().String()
		m.snapshots[id] = &mockSnapshot{
			UUID:      id,
			Name:      body.Name,
			VolUUID:   volumeID,
			Size:      volume.Size,
			CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "created but response lost"})
		return
	}

	// Idempotency: check if a snapshot with this name already exists.
	for _, snapshot := range m.snapshots {
		if snapshot.Name != body.Name {
			continue
		}
		if snapshot.VolUUID == volumeID && !m.strictSnapshotNameConflict {
			// Same source → idempotent success, return existing location.
			w.Header().Set("Location", fmt.Sprintf("/api/v2/clusters/%s/storage-pools/%s/snapshots/%s/",
				sanityClusterID, sanityPoolUUID, snapshot.UUID))
			w.WriteHeader(http.StatusCreated)
			return
		}
		// Different source (or strict mode: any duplicate name) → conflict.
		writeJSON(w, http.StatusConflict, map[string]string{"detail": "snapshot name already exists"})
		return
	}

	snapshotID := uuid.New().String()
	m.snapshots[snapshotID] = &mockSnapshot{
		UUID:      snapshotID,
		Name:      body.Name,
		VolUUID:   volumeID,
		Size:      volume.Size,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	w.Header().Set("Location", fmt.Sprintf("/api/v2/clusters/%s/storage-pools/%s/snapshots/%s/",
		sanityClusterID, sanityPoolUUID, snapshotID))
	w.WriteHeader(http.StatusCreated)
}

func (m *mockSBCLI) handleCloneVolume(w http.ResponseWriter, r *http.Request) {
	volume := m.lookupVolume(w, r.PathValue("volumeID"))
	if volume == nil {
		return
	}
	cloneName := r.URL.Query().Get("clone_name")
	m.lastCloneSource = volume.UUID
	newID := uuid.New().String()
	m.volumes[newID] = &mockVolume{UUID: newID, Name: cloneName, Size: volume.Size, HostID: volume.HostID}
	w.Header().Set("Location", fmt.Sprintf("/api/v2/clusters/%s/storage-pools/%s/volumes/%s/",
		sanityClusterID, sanityPoolUUID, newID))
	w.WriteHeader(http.StatusCreated)
}

func (m *mockSBCLI) handleListSnapshots(w http.ResponseWriter, _ *http.Request) {
	list := make([]map[string]any, 0, len(m.snapshots))
	for _, snapshot := range m.snapshots {
		lvolURL := fmt.Sprintf("/api/v2/clusters/%s/storage-pools/%s/volumes/%s/",
			sanityClusterID, sanityPoolUUID, snapshot.VolUUID)
		list = append(list, map[string]any{
			"id": snapshot.UUID, "name": snapshot.Name, "size": snapshot.Size, "lvol": lvolURL,
			"created_at": snapshot.CreatedAt,
		})
	}
	// Sort by id for deterministic pagination.
	sort.Slice(list, func(i, j int) bool {
		return list[i]["id"].(string) < list[j]["id"].(string)
	})
	writeJSON(w, http.StatusOK, list)
}

func (m *mockSBCLI) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request) {
	snapshotID := r.PathValue("snapshotID")
	if m.lookupSnapshot(w, snapshotID) == nil {
		return
	}
	delete(m.snapshots, snapshotID)
	w.WriteHeader(http.StatusNoContent)
}

// createVolume handles POST .../volumes/ for both plain create and clone-from-snapshot.
func (m *mockSBCLI) createVolume(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	m.createVolumeBodies = append(m.createVolumeBodies, raw)

	var body struct {
		Name       string `json:"name"`
		Size       string `json:"size"`
		SnapshotID string `json:"snapshot_id"`
		HostID     string `json:"host_id"`
	}
	_ = json.Unmarshal(raw, &body)

	if !m.allowDuplicateNames {
		for _, volume := range m.volumes {
			if volume.Name == body.Name {
				writeJSON(w, http.StatusConflict, map[string]string{
					"detail": "Volume " + body.Name + " exists",
				})
				return
			}
		}
	}

	// Default to 1 GiB, overridden by an explicit size when one is provided.
	size := int64(1 * 1024 * 1024 * 1024)
	if body.Size != "" {
		if parsed, err := strconv.ParseInt(body.Size, 10, 64); err == nil && parsed > 0 {
			size = parsed
		}
	}
	if body.SnapshotID != "" {
		snapshot := m.snapshots[body.SnapshotID]
		if snapshot == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"detail": "snapshot " + body.SnapshotID + " not found"})
			return
		}
		// Clone from snapshot: inherit snapshot size unless explicitly overridden.
		if body.Size == "" {
			size = snapshot.Size
		}
	}

	newID := uuid.New().String()

	// Simulate the control plane failing the create request without persisting
	// the lvol: the client sees an error and no volume comes into existence.
	if m.failCreateOnce {
		m.failCreateOnce = false
		writeJSON(w, http.StatusInternalServerError, map[string]string{"detail": "internal error creating volume"})
		return
	}

	hostID := body.HostID
	if body.SnapshotID != "" {
		if source := m.volumes[m.snapshots[body.SnapshotID].VolUUID]; source != nil {
			// A clone lands beside the volume its snapshot was taken of.
			hostID = source.HostID
		}
	}
	m.volumes[newID] = &mockVolume{UUID: newID, Name: body.Name, Size: size, HostID: hostID, NDCS: m.volumeNDCS}
	w.Header().Set("Location", fmt.Sprintf("/api/v2/clusters/%s/storage-pools/%s/volumes/%s/",
		sanityClusterID, sanityPoolUUID, newID))
	w.WriteHeader(http.StatusCreated)
}

// --- consistency-group mock state (design §9, §10) ---

type mockGenMember struct {
	LvolID string
	SnapID string
	Ready  bool
}

type mockGroup struct {
	UUID    string
	Members []string // lvol UUIDs with an open epoch
	LastSeq int
	Gens    map[int][]mockGenMember
	// Group-replication state the driver's group-handle routing drives.
	PolicyID         string
	Promoted         bool
	Demoted          bool
	DemoteConverging bool // when set, /demote answers 202 (still converging)
	FailbackSource   string
	LastReplicatedAt int64  // Unix seconds surfaced by /replication/status
	ReplState        string // the state /replication/status serves, in_sync when empty
}

// seedGroup registers a group with the given member lvol UUIDs and stamps each
// as a group member on its volume record.
func (m *mockSBCLI) seedGroup(groupID string, memberUUIDs ...string) {
	m.groups[groupID] = &mockGroup{UUID: groupID, Members: memberUUIDs, Gens: map[int][]mockGenMember{}}
	for _, id := range memberUUIDs {
		if v, ok := m.volumes[id]; ok {
			v.GroupID = sanityClusterID + "/" + groupID
		} else {
			m.volumes[id] = &mockVolume{UUID: id, Name: id, Size: 1 << 30, GroupID: sanityClusterID + "/" + groupID}
		}
	}
}

func (m *mockSBCLI) handleListGroups(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	rows := make([]map[string]any, 0, len(m.groups))
	for id, g := range m.groups {
		gname := "cg-" + id
		if name != "" && name != gname {
			continue
		}
		rows = append(rows, map[string]any{
			"id": id, "cluster_id": r.PathValue("clusterID"), "name": gname,
			"member_count": len(g.Members), "last_group_seq": g.LastSeq,
		})
	}
	writeJSON(w, http.StatusOK, rows)
}

func (m *mockSBCLI) handleConfigureGroupReplication(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	if g == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "group not found"})
		return
	}
	var body struct {
		ReplicationPolicyID *string `json:"replication_policy_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.ReplicationPolicyID == nil {
		g.PolicyID = ""
	} else {
		g.PolicyID = *body.ReplicationPolicyID
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockSBCLI) handleGroupFailover(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	if g == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "group not found"})
		return
	}
	g.Promoted = true
	writeJSON(w, http.StatusOK, map[string]any{"members": []any{}})
}

func (m *mockSBCLI) handleReplicatedGroupFailover(w http.ResponseWriter, r *http.Request) {
	m.replicatedFailovers = append(m.replicatedFailovers,
		r.PathValue("clusterID")+"/"+r.PathValue("sourceClusterID")+"/"+r.PathValue("groupID"))
	if m.replicatedFailoverStatus != 0 {
		writeJSON(w, m.replicatedFailoverStatus, map[string]string{"detail": "no complete replicated generation"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": []any{}})
}

func (m *mockSBCLI) handleGroupDemote(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	if g == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "group not found"})
		return
	}
	if g.DemoteConverging {
		writeJSON(w, http.StatusAccepted, map[string]any{"demoted": false})
		return
	}
	g.Demoted = true
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockSBCLI) handleGroupFailback(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	if g == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "group not found"})
		return
	}
	var body struct {
		SourceClusterID *string `json:"source_cluster_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.SourceClusterID != nil {
		g.FailbackSource = *body.SourceClusterID
	}
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockSBCLI) handleGroupReplicationStatus(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	if g == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "group not found"})
		return
	}
	out := map[string]any{"role": "source", "state": "in_sync", "member_count": len(g.Members)}
	if g.ReplState != "" {
		out["state"] = g.ReplState
	}
	if g.LastReplicatedAt != 0 {
		out["last_replicated_at"] = time.Unix(g.LastReplicatedAt, 0).UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, out)
}

func (m *mockSBCLI) handleGroupResolution(w http.ResponseWriter, r *http.Request) {
	body, ok := m.groupResolution[r.PathValue("groupID")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "Not Found"})
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func (m *mockSBCLI) handleReplicatedGroupResolution(w http.ResponseWriter, r *http.Request) {
	source, group := r.PathValue("sourceClusterID"), r.PathValue("groupID")
	body, ok := m.replicatedGroupResolution[source+"/"+group]
	if !ok {
		body = map[string]any{"cluster_id": source, "group_id": group,
			"active_cluster_id": "", "active_group_id": "", "members": []any{}}
	}
	writeJSON(w, http.StatusOK, body)
}

func (m *mockSBCLI) handleGroupMembers(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	if g == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "group not found"})
		return
	}
	rows := make([]map[string]any, 0, len(g.Members))
	for _, id := range g.Members {
		rows = append(rows, map[string]any{"lvol_id": id, "joined_seq": 1, "removed_seq": 0, "online": true})
	}
	writeJSON(w, http.StatusOK, rows)
}

func (m *mockSBCLI) generationJSON(g *mockGroup, seq int) map[string]any {
	members := g.Gens[seq]
	rows := make([]map[string]any, 0, len(members))
	for _, mm := range members {
		rows = append(rows, map[string]any{"lvol_id": mm.LvolID, "snapshot_id": mm.SnapID, "ready": mm.Ready})
	}
	return map[string]any{
		"group_seq": seq, "created_at": 100, "expected": len(g.Members),
		"present": len(members), "complete": len(members) >= len(g.Members) && len(g.Members) > 0,
		"members": rows,
	}
}

func (m *mockSBCLI) handleTakeGroupSnapshot(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	if g == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "group not found"})
		return
	}
	g.LastSeq++
	members := make([]mockGenMember, 0, len(g.Members))
	for _, id := range g.Members {
		members = append(members, mockGenMember{LvolID: id, SnapID: uuid.New().String(), Ready: true})
	}
	g.Gens[g.LastSeq] = members
	writeJSON(w, http.StatusOK, m.generationJSON(g, g.LastSeq))
}

func (m *mockSBCLI) handleGetGroupGeneration(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	seq, _ := strconv.Atoi(r.PathValue("seq"))
	if g == nil || g.Gens[seq] == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "generation not found"})
		return
	}
	writeJSON(w, http.StatusOK, m.generationJSON(g, seq))
}

func (m *mockSBCLI) handleDeleteGroupGeneration(w http.ResponseWriter, r *http.Request) {
	g := m.groups[r.PathValue("groupID")]
	seq, _ := strconv.Atoi(r.PathValue("seq"))
	if g == nil || g.Gens[seq] == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"detail": "generation not found"})
		return
	}
	delete(g.Gens, seq)
	w.WriteHeader(http.StatusNoContent)
}

// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/simplyblock/atlas/errs"
	"github.com/simplyblock/atlas/internal/cpapi"
	"github.com/simplyblock/atlas/lvol"
)

// MigrationKind is what one migration moves.
//
// The control plane decides it rather than the caller: a subsystem configured
// for several namespaces migrates as one coordinated group, and one configured
// for a single namespace migrates that volume. A request therefore names a
// target node and nothing about the shape, and the answer says which was made.
type MigrationKind string

const (
	// MigrationOfVolume moves one volume, and reports its snapshot progress.
	MigrationOfVolume MigrationKind = "volume"

	// MigrationOfSubsystem moves every namespace of one subsystem together, and
	// reports how many members that is rather than any one volume's progress.
	MigrationOfSubsystem MigrationKind = "subsystem"
)

var (
	// ErrMigrationBlocked is a create the control plane cannot accept yet,
	// because of a condition that clears by itself: the cluster is rebalancing,
	// a node has a data migration in progress, or another migration of the
	// subsystem is active. Waiting and asking again is the answer to it.
	ErrMigrationBlocked = errors.New("the control plane cannot accept the migration yet")

	// ErrMigrationAlreadyOnTarget is a create refused because the volume is
	// already on the target node, which is the state the migration asks for.
	ErrMigrationAlreadyOnTarget = errors.New("the volume is already on the target node")

	// ErrMigrationNotActive is a cancel refused because the migration has
	// already ended, done, failed, or canceled, so there is nothing to cancel.
	ErrMigrationNotActive = errors.New("the migration is not active")
)

// Migration is a migration between storage nodes, of either kind.
//
// The two shapes are one type because they arrive from one endpoint, in one
// list, under one id, and a caller that asked for a migration by id cannot know
// in advance which came back. Kind says which, and the fields it does not apply
// to are the zero value.
type Migration struct {
	Kind MigrationKind

	ID           string
	SourceNodeID string
	TargetNodeID string
	Phase        string
	Status       string
	ErrorMessage string

	// LvolID and the progress counters describe a volume's migration, and are
	// empty for a subsystem's: a group has no single volume whose snapshots
	// could be counted.
	LvolID        string
	RetryCount    int
	MaxRetries    int
	SnapsMigrated int
	SnapsTotal    int

	// TargetNQN, MemberCount, and ClusterID describe a subsystem's migration:
	// the subsystem the members land on, and how many there are. TargetNQN is
	// also filled for a volume's migration, from the paths below, because the
	// shape carries no such field of its own and the NQN is what a host asks
	// the target for.
	TargetNQN   string
	MemberCount int
	ClusterID   string

	// Paths are the NVMe-oF endpoints the target answers the migrated
	// subsystem on, in the control plane's priority order.
	//
	// They arrive with the migration's creation and with nothing else: a
	// migration read back by id carries none, so a caller that means to use
	// them keeps what the create returned. That window is what they are for.
	// A created migration copies nothing until it is continued, and in between
	// every host consuming the subsystem has to be able to reach the target,
	// which is checked by connecting these paths and finding them established
	// and not yet serving.
	Paths []lvol.Endpoint
}

func volumeMigration(d cpapi.MigrationDTO) Migration {
	m := Migration{
		Kind:          MigrationOfVolume,
		ID:            d.Id.String(),
		SourceNodeID:  d.SourceNodeId,
		TargetNodeID:  d.TargetNodeId,
		Phase:         d.Phase,
		Status:        d.Status,
		ErrorMessage:  d.ErrorMessage,
		LvolID:        d.LvolId,
		RetryCount:    d.RetryCount,
		MaxRetries:    d.MaxRetries,
		SnapsMigrated: d.SnapsMigrated,
		SnapsTotal:    d.SnapsTotal,
	}
	m.Paths, m.TargetNQN = migrationPaths(d.ConnectStrings)
	return m
}

func subsystemMigration(d cpapi.BatchMigrationDTO) Migration {
	m := Migration{
		Kind:         MigrationOfSubsystem,
		ID:           d.Id.String(),
		SourceNodeID: d.SourceNodeId,
		TargetNodeID: d.TargetNodeId,
		Phase:        d.Phase,
		Status:       d.Status,
		ErrorMessage: d.ErrorMessage,
		TargetNQN:    d.TargetNqn,
		MemberCount:  d.MemberCount,
		ClusterID:    d.ClusterId,
	}
	paths, nqn := migrationPaths(d.ConnectStrings)
	m.Paths = paths
	if m.TargetNQN == "" {
		m.TargetNQN = nqn
	}
	return m
}

// migrationPaths reads a migration's connect entries, and returns the NQN they
// lead to alongside them.
//
// The NQN comes off the first entry rather than being collected from all of
// them: every path of one migration answers the same subsystem, since that is
// what makes them paths to one thing rather than a list of unrelated targets.
func migrationPaths(entries *[]cpapi.NvmeConnectEntry) ([]lvol.Endpoint, string) {
	if entries == nil || len(*entries) == 0 {
		return nil, ""
	}
	paths := make([]lvol.Endpoint, 0, len(*entries))
	for _, e := range *entries {
		paths = append(paths, endpointOf(e))
	}
	return paths, (*entries)[0].Nqn
}

// migrationFromJSON reads whichever shape arrived.
//
// The kind is decided on a field the other shape does not have rather than on
// whether a decode succeeds, because both decode: JSON ignores the fields it
// does not recognize and zeroes the ones it does not find, so a group read as a
// volume's migration is a migration of volume "" with no snapshots, which reads
// as a finished one.
func migrationFromJSON(what string, raw json.RawMessage) (Migration, error) {
	var probe struct {
		LvolID      *string `json:"lvol_id"`
		MemberCount *int    `json:"member_count"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return Migration{}, fmt.Errorf("%s: decode migration: %w", what, err)
	}

	switch {
	case probe.LvolID != nil:
		var d cpapi.MigrationDTO
		if err := json.Unmarshal(raw, &d); err != nil {
			return Migration{}, fmt.Errorf("%s: decode a volume's migration: %w", what, err)
		}
		return volumeMigration(d), nil
	case probe.MemberCount != nil:
		var d cpapi.BatchMigrationDTO
		if err := json.Unmarshal(raw, &d); err != nil {
			return Migration{}, fmt.Errorf("%s: decode a subsystem's migration: %w", what, err)
		}
		return subsystemMigration(d), nil
	default:
		// A body that deserialized and carries neither key is the version skew
		// errs.ErrInvalidResponse names, and it classifies the same way every
		// other unreadable response does: retrying will not help.
		return Migration{}, fmt.Errorf(
			"%w: %s: neither a volume's migration, which carries lvol_id, nor a "+
				"subsystem's, which carries member_count", errs.ErrInvalidResponse, what)
	}
}

// ListMigrations returns the migrations of the subsystem with the given NQN,
// of both kinds, as the control plane returns them.
func (c *Client) ListMigrations(ctx context.Context, clusterID, nqn string) ([]Migration, error) {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return nil, err
	}
	resp, err := c.api.ClustersSubsystemsMigrationsListApiV2ClustersClusterIdSubsystemsNqnMigrationsGetWithResponse(
		ctx, cluster, nqn)
	if err != nil {
		return nil, fmt.Errorf("list migrations of subsystem %s: %w", nqn, err)
	}
	what := "migrations of subsystem " + nqn
	raws, err := decodeBody[[]json.RawMessage](what, resp.StatusCode(), resp.Body)
	if err != nil {
		return nil, err
	}
	out := make([]Migration, 0, len(raws))
	for _, raw := range raws {
		m, err := migrationFromJSON(what, raw)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// GetMigration returns one migration of the subsystem with the given NQN. It
// wraps errs.ErrNotFound when the migration does not exist.
func (c *Client) GetMigration(ctx context.Context, clusterID, nqn, migrationID string) (Migration, error) {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return Migration{}, err
	}
	migration, err := parseUUID("migration id", migrationID)
	if err != nil {
		return Migration{}, err
	}
	resp, err := c.api.ClustersSubsystemsMigrationsDetailApiV2ClustersClusterIdSubsystemsNqnMigrationsMigrationIdGetWithResponse(
		ctx, cluster, nqn, migration)
	if err != nil {
		return Migration{}, fmt.Errorf("get migration %s: %w", migrationID, err)
	}
	what := "migration " + migrationID
	raw, err := decodeBody[json.RawMessage](what, resp.StatusCode(), resp.Body)
	if err != nil {
		return Migration{}, err
	}
	return migrationFromJSON(what, raw)
}

// CancelMigration cancels a migration, of either kind. A migration that has
// already ended is refused with ErrMigrationNotActive, and one the control
// plane no longer knows with errs.ErrNotFound.
func (c *Client) CancelMigration(ctx context.Context, clusterID, nqn, migrationID string) error {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return err
	}
	migration, err := parseUUID("migration id", migrationID)
	if err != nil {
		return err
	}
	resp, err := c.api.ClustersSubsystemsMigrationsCancelApiV2ClustersClusterIdSubsystemsNqnMigrationsMigrationIdDeleteWithResponse(
		ctx, cluster, nqn, migration)
	if err != nil {
		return fmt.Errorf("cancel migration %s: %w", migrationID, err)
	}
	return cancelRefusal(migrationActionResult("cancel migration "+migrationID, resp.StatusCode(), resp.Body))
}

// ContinueMigration resumes a paused migration, of either kind, which is what a
// pre-created one is until something takes the next step.
func (c *Client) ContinueMigration(ctx context.Context, clusterID, nqn, migrationID string) error {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return err
	}
	migration, err := parseUUID("migration id", migrationID)
	if err != nil {
		return err
	}
	resp, err := c.api.ClustersSubsystemsMigrationsContinueApiV2ClustersClusterIdSubsystemsNqnMigrationsMigrationIdContinuePostWithResponse(
		ctx, cluster, nqn, migration, cpapi.UnderscoreContinueParams{})
	if err != nil {
		return fmt.Errorf("continue migration %s: %w", migrationID, err)
	}
	return migrationActionResult("continue migration "+migrationID, resp.StatusCode(), resp.Body)
}

// CreateMigration starts migrating the subsystem with the given NQN to the
// target storage node and returns the migration that was created, whichever
// kind the control plane made of it. A refusal that clears by itself is
// ErrMigrationBlocked, and one saying the volume is already on the target is
// ErrMigrationAlreadyOnTarget.
func (c *Client) CreateMigration(ctx context.Context, clusterID, nqn, targetNodeID string) (Migration, error) {
	cluster, err := parseUUID("cluster id", clusterID)
	if err != nil {
		return Migration{}, err
	}
	target, err := parseUUID("target node id", targetNodeID)
	if err != nil {
		return Migration{}, err
	}
	// No response-format parameter: the control plane's own default is the full
	// body, which is the migration this returns.
	resp, err := c.api.ClustersSubsystemsMigrationsCreateApiV2ClustersClusterIdSubsystemsNqnMigrationsPostWithResponse(
		ctx, cluster, nqn, nil, cpapi.UnderscoreMigrationParams{TargetNodeId: target})
	if err != nil {
		return Migration{}, fmt.Errorf("create migration for subsystem %s: %w", nqn, err)
	}
	what := "create migration for subsystem " + nqn
	raw, err := decodeBody[json.RawMessage](what, resp.StatusCode(), resp.Body)
	if err != nil {
		return Migration{}, createRefusal(err, targetNodeID)
	}
	return migrationFromJSON(what, raw)
}

// migrationRefusal is a control-plane answer that also carries the sentinel its
// wording stands for. It reads as the answer itself, and matches both the
// *StatusError, for the control plane's words, and the sentinel, for what the
// caller does about it.
type migrationRefusal struct {
	*StatusError
	sentinel error
}

func (e *migrationRefusal) Unwrap() []error { return []error{e.StatusError, e.sentinel} }

// createRefusal names a refused create. Release 26.3 answers every refusal
// with a 400 and leaves the reason in the wording, while later releases answer
// the ones that clear by themselves with a 409, so the 400 wordings are matched
// here and both come out as ErrMigrationBlocked. The wordings are the control
// plane's own, from migration_controller.py, matched narrowly so that a refusal
// no retry changes is still reported as one.
func createRefusal(err error, targetNodeID string) error {
	var answer *StatusError
	if !errors.As(err, &answer) {
		return err
	}
	body := strings.ToLower(answer.Body)
	switch {
	case answer.StatusCode == http.StatusConflict:
		return &migrationRefusal{answer, ErrMigrationBlocked}
	case answer.StatusCode != http.StatusBadRequest:
		return err
	case strings.Contains(body, "is rebalancing"),
		strings.Contains(body, "data migration in progress"),
		strings.Contains(body, "already exists") && strings.Contains(body, "migration"):
		return &migrationRefusal{answer, ErrMigrationBlocked}
	case strings.Contains(body, "is already on node "+strings.ToLower(targetNodeID)):
		return &migrationRefusal{answer, ErrMigrationAlreadyOnTarget}
	}
	return err
}

// cancelRefusal names a cancel refused because the migration has already
// ended. Every release answers it with a 400 saying the migration, or the
// subsystem's group, is not active.
func cancelRefusal(err error) error {
	var answer *StatusError
	if errors.As(err, &answer) && answer.StatusCode == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(answer.Body), "is not active") {
		return &migrationRefusal{answer, ErrMigrationNotActive}
	}
	return err
}

// migrationActionResult treats any 2xx as success for the fire-and-forget
// cancel and continue actions, whose bodies are untyped in the spec.
func migrationActionResult(what string, code int, body []byte) error {
	if code >= 200 && code < 300 {
		return nil
	}
	return respError(what, code, body)
}

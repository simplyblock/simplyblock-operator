// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

type ClusterResponse struct {
	UUID              string
	Secret            string
	NQN               string
	Status            string
	Rebalancing       bool
	Shrinking         bool
	NDCS              int
	NPCS              int
	MaxFaultTolerance int
}

type clusterResponsePayload struct {
	ID                string `json:"id"`
	Secret            string `json:"secret"`
	NQN               string `json:"nqn"`
	Status            string `json:"status"`
	Rebalancing       bool   `json:"is_re_balancing"`
	Shrinking         bool   `json:"is_shrinking"`
	NDCS              int    `json:"distr_ndcs"`
	NPCS              int    `json:"distr_npcs"`
	MaxFaultTolerance int    `json:"max_fault_tolerance"`
}

func ParseClusterResponse(body []byte) (ClusterResponse, error) {
	var payload clusterResponsePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return ClusterResponse{}, err
	}

	if payload.ID == "" {
		return ClusterResponse{}, fmt.Errorf("cluster response missing id: %s", ErrorDetail(body))
	}

	return ClusterResponse{
		UUID:              payload.ID,
		Secret:            payload.Secret,
		NQN:               payload.NQN,
		Status:            payload.Status,
		Rebalancing:       payload.Rebalancing,
		Shrinking:         payload.Shrinking,
		NDCS:              payload.NDCS,
		NPCS:              payload.NPCS,
		MaxFaultTolerance: payload.MaxFaultTolerance,
	}, nil
}

// GetCluster reads one cluster by its id.
func (c *Client) GetCluster(ctx context.Context, clusterUUID string) (ClusterResponse, error) {
	endpoint := fmt.Sprintf("/api/v2/clusters/%s/", clusterUUID)
	body, status, err := c.Do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ClusterResponse{}, fmt.Errorf("get cluster %s: %w", clusterUUID, err)
	}
	if status >= 300 {
		return ClusterResponse{}, fmt.Errorf("get cluster %s: status %d: %s", clusterUUID, status, ErrorDetail(body))
	}
	return ParseClusterResponse(body)
}

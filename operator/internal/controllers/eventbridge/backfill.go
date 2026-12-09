package eventbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// NewBackfill reads a cluster's most recent log entries over the API: the
// route the stream is a watch of, with a limit instead of its tail.
func NewBackfill(api *webapi.Client) func(ctx context.Context, clusterID string, limit int) ([]subscriptions.LogEntry, error) {
	return func(ctx context.Context, clusterID string, limit int) ([]subscriptions.LogEntry, error) {
		path := fmt.Sprintf("/api/v2/clusters/%s/logs?limit=%d", clusterID, limit)
		body, status, err := api.Do(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, fmt.Errorf("read the event log of cluster %s: %w", clusterID, err)
		}
		if status >= 300 {
			return nil, fmt.Errorf("read the event log of cluster %s: status %d: %s",
				clusterID, status, webapi.ErrorDetail(body))
		}
		var entries []subscriptions.LogEntry
		if err := json.Unmarshal(body, &entries); err != nil {
			return nil, fmt.Errorf("decode the event log of cluster %s: %w", clusterID, err)
		}
		return entries, nil
	}
}

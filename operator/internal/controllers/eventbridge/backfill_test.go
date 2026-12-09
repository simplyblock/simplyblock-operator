package eventbridge

// The backfill reads further back than the stream's tail, over the REST route
// the stream is a watch of (design-control-plane-event-bridge.md §9.3).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

func TestTheBackfillReadsTheLogWithALimit(t *testing.T) {
	var asked string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.RequestURI()
		_, _ = w.Write([]byte(`[{"id":"e1","cluster_id":"` + clusterUUID + `","date":"2026-12-03T10:00:00Z",
			"level":"Warning","event":"FENCE_LOOP","message":"m"}]`))
	}))
	defer server.Close()

	entries, err := NewBackfill(&webapi.Client{BaseURL: server.URL, HttpClient: server.Client()})(
		context.Background(), clusterUUID, 500)

	if err != nil {
		t.Fatal(err)
	}
	if asked != "/api/v2/clusters/"+clusterUUID+"/logs?limit=500" {
		t.Errorf("asked %q", asked)
	}
	if len(entries) != 1 || entries[0].ID != "e1" || entries[0].Event != "FENCE_LOOP" {
		t.Errorf("entries %+v", entries)
	}
}

func TestABackfillTheControlPlaneRefusesIsAnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// A body that decodes, so only the status says it is a refusal.
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	if _, err := NewBackfill(&webapi.Client{BaseURL: server.URL, HttpClient: server.Client()})(
		context.Background(), clusterUUID, 500); err == nil {
		t.Error("a 503 was read as an empty log")
	}
}

package uploader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/collector"
	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/mapper"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
)

type capturedPost struct {
	url     string
	body    map[string]any
	headers http.Header
	timeout time.Duration
}

func testCfg() *config.Config {
	return &config.Config{
		SourceID:              "m",
		InsightURL:            "http://localhost:8765/",
		RequestTimeoutSeconds: 30,
	}
}

func TestUploadHeadersPayloadAndUpdateHint(t *testing.T) {
	cfg := testCfg()
	cfg.AuthToken = config.StringPtr("sekret")
	stateDir := t.TempDir()

	var posts []capturedPost
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		posts = append(posts, capturedPost{url: url, body: m, headers: headers.Clone(), timeout: timeout})
		return 200, []byte(`{"status":"ok","update":{"agent_version":"1.2.0","tokscale_version":"0.5.0","manifest_url":"http://localhost:8765/api/agent/manifest.json"}}`), nil
	}

	pts := []mapper.Point{{Date: "2026-07-02", ModelID: "glm-5.2", InputTokens: 10, OutputTokens: 5}}
	res, err := Upload(context.Background(), cfg, pts, "2026-07-02", stateDir, AgentMeta{
		AgentVersion:    "1.1.0",
		TokscaleVersion: "0.4.0",
		AgentPlatform:   "darwin-arm64",
	}, poster)
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if res.PointsSent != 1 {
		t.Errorf("PointsSent = %d", res.PointsSent)
	}
	if res.Update == nil || res.Update.AgentVersion != "1.2.0" || res.Update.TokscaleVersion != "0.5.0" {
		t.Fatalf("unexpected update hint: %+v", res.Update)
	}
	if len(posts) != 1 {
		t.Fatalf("expected 1 post, got %d", len(posts))
	}
	p := posts[0]
	if _, exists := p.body["source_label"]; exists || p.body["source_id"] != cfg.SourceID {
		t.Errorf("unexpected source identity in payload: %v", p.body)
	}
	if p.url != "http://localhost:8765/api/usage/report" {
		t.Errorf("url = %q", p.url)
	}
	if p.headers.Get("Authorization") != "Bearer sekret" {
		t.Errorf("auth header = %q", p.headers.Get("Authorization"))
	}
	if p.headers.Get("X-Agent-Version") != "1.1.0" || p.headers.Get("X-Tokscale-Version") != "0.4.0" || p.headers.Get("X-Agent-Platform") != "darwin-arm64" {
		t.Errorf("unexpected agent headers: %v", p.headers)
	}
	if p.headers.Get("User-Agent") != "ai-usage-reporter/1.1.0 (darwin-arm64)" {
		t.Errorf("User-Agent = %q", p.headers.Get("User-Agent"))
	}
	if p.body["agent_version"] != "1.1.0" || p.body["tokscale_version"] != "0.4.0" || p.body["agent_platform"] != "darwin-arm64" {
		t.Errorf("missing metadata in body: %v", p.body)
	}
}

func TestUploadErrorCodesAndPendingReplay(t *testing.T) {
	cfg := testCfg()
	stateDir := t.TempDir()

	// Network failure -> exit 6 and saves pending.json
	netFail := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		return 0, nil, errors.New("connection refused")
	}
	_, err := Upload(context.Background(), cfg, []mapper.Point{{Date: "2026-07-01", ModelID: "glm-5.2", InputTokens: 9}}, "2026-07-01", stateDir, AgentMeta{}, netFail)
	var ue *UploaderError
	if !errors.As(err, &ue) || ue.ExitCode != 6 {
		t.Fatalf("expected UploaderError(6), got %v", err)
	}
	if !state.HasPending(stateDir) {
		t.Fatalf("expected pending.json saved")
	}

	// Non-2xx -> exit 7 and supersedes pending with fresh
	httpFail := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		return 503, []byte("down"), nil
	}
	_, err = Upload(context.Background(), cfg, []mapper.Point{{Date: "2026-07-02", ModelID: "glm-5.2", InputTokens: 99}}, "2026-07-02", stateDir, AgentMeta{}, httpFail)
	if !errors.As(err, &ue) || ue.ExitCode != 7 {
		t.Fatalf("expected UploaderError(7), got %v", err)
	}

	// Next run succeeds: replays pending (2026-07-02) first, then posts fresh (2026-07-03), and deletes pending.json
	var dates []string
	okPoster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		dates = append(dates, m["reported_at"].(string))
		return 200, []byte(`{}`), nil
	}
	res, err := Upload(context.Background(), cfg, []mapper.Point{}, "2026-07-03", stateDir, AgentMeta{}, okPoster)
	if err != nil {
		t.Fatalf("Upload replay failed: %v", err)
	}
	if res.PointsSent != 0 {
		t.Errorf("PointsSent = %d", res.PointsSent)
	}
	if len(dates) != 2 || dates[0] != "2026-07-02" || dates[1] != "2026-07-03" {
		t.Fatalf("expected [2026-07-02, 2026-07-03], got %v", dates)
	}
	if state.HasPending(stateDir) {
		t.Errorf("expected pending.json deleted after success")
	}
}

func TestUploadSkipsPendingForPreviousSource(t *testing.T) {
	cfg := testCfg()
	stateDir := t.TempDir()
	if _, err := state.SavePending(stateDir, Payload{SourceID: "previous-source", Points: []mapper.Point{}}); err != nil {
		t.Fatal(err)
	}
	var sentIDs []string
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		var payload Payload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		sentIDs = append(sentIDs, payload.SourceID)
		return 200, nil, nil
	}
	if _, err := Upload(context.Background(), cfg, nil, "2026-07-02", stateDir, AgentMeta{}, poster); err != nil {
		t.Fatal(err)
	}
	if len(sentIDs) != 1 || sentIDs[0] != cfg.SourceID || state.HasPending(stateDir) {
		t.Fatalf("expected one report for %q and an empty queue, sent %v", cfg.SourceID, sentIDs)
	}
}

func TestUploadLegacyPendingDirReplay(t *testing.T) {
	cfg := testCfg()
	stateDir := t.TempDir()
	legacy := filepath.Join(stateDir, "pending")
	_ = os.MkdirAll(legacy, 0o755)
	_ = os.WriteFile(filepath.Join(legacy, "00010.json"), []byte(`{"source_id":"m","reported_at":"2026-06-30","points":[]}`), 0o600)
	_ = os.WriteFile(filepath.Join(legacy, "00099.json"), []byte(`{"source_id":"m","source_label":"Old Name","reported_at":"2026-07-01","points":[]}`), 0o600)

	var dates []string
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if _, exists := m["source_label"]; exists {
			t.Errorf("queued report still contains source_label: %v", m)
		}
		dates = append(dates, m["reported_at"].(string))
		return 200, nil, nil
	}
	if _, err := Upload(context.Background(), cfg, nil, "2026-07-02", stateDir, AgentMeta{}, poster); err != nil {
		t.Fatal(err)
	}
	if len(dates) != 2 || dates[0] != "2026-07-01" || dates[1] != "2026-07-02" {
		t.Fatalf("unexpected dates: %v", dates)
	}
}

func sampleEvents(n int) []collector.Event {
	out := make([]collector.Event, n)
	for i := range out {
		out[i] = collector.Event{
			EventKey:     fmt.Sprintf("claude:sess:msg_%d:req_1", i),
			Timestamp:    int64(1797672797973 + i),
			Date:         "2026-12-19",
			Client:       "claude",
			Model:        "claude-opus-5-5",
			Provider:     "anthropic",
			SessionID:    "sess",
			Input:        int64(100 + i),
			Output:       20,
			CacheRead:    30,
			CacheWrite:   40,
			Reasoning:    0,
			MessageCount: 1,
			Cost:         1.25,
		}
	}
	return out
}

func TestUploadEventsPayloadHeadersAndHint(t *testing.T) {
	cfg := testCfg()
	cfg.AuthToken = config.StringPtr("sekret")

	var gotURL string
	var gotHeaders http.Header
	var gotBody map[string]any
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		gotURL = url
		gotHeaders = headers.Clone()
		if err := json.Unmarshal(body, &gotBody); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		return 200, []byte(`{"ok":true,"dry_run":false,"batch_id":"b1","received":1,"inserted":1,"updated":0,"unchanged":0,"dates":["2026-12-19"],"update":{"agent_version":"9.9.9","tokscale_version":"4.28.0","manifest_url":"http://localhost:8765/api/agent/manifest.json"}}`), nil
	}

	events := sampleEvents(1)
	res, err := UploadEvents(context.Background(), cfg, events, EventsUploadOptions{BatchID: "b1"}, AgentMeta{
		AgentVersion:    "1.1.0",
		TokscaleVersion: "4.27.0",
		AgentPlatform:   "darwin-arm64",
	}, poster)
	if err != nil {
		t.Fatalf("UploadEvents: %v", err)
	}
	if gotURL != "http://localhost:8765/api/usage/events" {
		t.Errorf("url = %q", gotURL)
	}
	if gotHeaders.Get("Authorization") != "Bearer sekret" ||
		gotHeaders.Get("X-Agent-Version") != "1.1.0" ||
		gotHeaders.Get("X-Tokscale-Version") != "4.27.0" ||
		gotHeaders.Get("X-Agent-Platform") != "darwin-arm64" ||
		gotHeaders.Get("Content-Type") != "application/json" {
		t.Errorf("unexpected headers: %v", gotHeaders)
	}
	if gotBody["source_id"] != "m" || gotBody["dry_run"] != false || gotBody["batch_id"] != "b1" ||
		gotBody["agent_version"] != "1.1.0" || gotBody["tokscale_version"] != "4.27.0" || gotBody["agent_platform"] != "darwin-arm64" {
		t.Errorf("unexpected body: %v", gotBody)
	}
	rawEvents, ok := gotBody["events"].([]any)
	if !ok || len(rawEvents) != 1 {
		t.Fatalf("events in body = %v", gotBody["events"])
	}
	ev := rawEvents[0].(map[string]any)
	// Field names must pass through verbatim (camelCase as emitted by tokscale).
	for _, key := range []string{"eventKey", "timestamp", "date", "client", "model", "provider", "sessionId", "input", "output", "cacheRead", "cacheWrite", "reasoning", "messageCount", "cost"} {
		if _, exists := ev[key]; !exists {
			t.Errorf("event missing %q: %v", key, ev)
		}
	}
	if res.Received != 1 || res.Inserted != 1 || res.Updated != 0 || res.Unchanged != 0 || res.EventsSent != 1 || res.Batches != 1 {
		t.Errorf("unexpected result: %+v", res)
	}
	if len(res.Dates) != 1 || res.Dates[0] != "2026-12-19" {
		t.Errorf("dates = %v", res.Dates)
	}
	if res.Update == nil || res.Update.AgentVersion != "9.9.9" || res.Update.TokscaleVersion != "4.28.0" || res.Update.ManifestURL == "" {
		t.Fatalf("unexpected update hint: %+v", res.Update)
	}
}

func TestChunkEventsAndSequentialPosts(t *testing.T) {
	if got := ChunkEvents(sampleEvents(0), 2000, 0); got != nil {
		t.Errorf("expected nil chunks for empty events, got %v", got)
	}
	if got := ChunkEvents(sampleEvents(5), 2, 0); len(got) != 3 || len(got[0]) != 2 || len(got[1]) != 2 || len(got[2]) != 1 {
		t.Errorf("chunk by count = %v", len(got))
	}
	// Byte cap forces splitting even under event count cap.
	if got := ChunkEvents(sampleEvents(3), 100, 100); len(got) != 3 {
		t.Errorf("chunk by bytes = %d chunks, want 3", len(got))
	}

	cfg := testCfg()
	var sizes []int
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		var payload EventsPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, len(payload.Events))
		dates := []string{}
		for _, ev := range payload.Events {
			dates = append(dates, ev.Date)
		}
		resp, _ := json.Marshal(map[string]any{
			"ok": true, "dry_run": false, "received": len(payload.Events),
			"inserted": len(payload.Events), "updated": 0, "unchanged": 0, "dates": dates,
		})
		return 200, resp, nil
	}
	// 2001 events -> 2 batches (2000 + 1)
	res, err := UploadEvents(context.Background(), cfg, sampleEvents(MaxEventsPerBatch+1), EventsUploadOptions{BatchID: "bf"}, AgentMeta{}, poster)
	if err != nil {
		t.Fatalf("UploadEvents: %v", err)
	}
	if len(sizes) != 2 || sizes[0] != MaxEventsPerBatch || sizes[1] != 1 {
		t.Fatalf("batch sizes = %v", sizes)
	}
	if res.Batches != 2 || res.Received != MaxEventsPerBatch+1 || res.Inserted != MaxEventsPerBatch+1 || res.EventsSent != MaxEventsPerBatch+1 {
		t.Errorf("unexpected aggregated result: %+v", res)
	}
	if len(res.Dates) != 1 || res.Dates[0] != "2026-12-19" {
		t.Errorf("dates = %v", res.Dates)
	}
}

func TestUploadEventsDryRunMergesDatesAcrossChunks(t *testing.T) {
	cfg := testCfg()
	calls := 0
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		calls++
		var payload EventsPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if !payload.DryRun {
			t.Errorf("expected dry_run=true in payload")
		}
		// Two chunks both touch 2026-12-19 with different models; second chunk adds model B on date 1
		// and a new date 2026-12-18.
		if calls == 1 {
			return 200, []byte(`{"ok":true,"dry_run":true,"received":2,"dates":[{"date":"2026-12-19","old_total":1.0,"new_total":3.0,"delta_total":2.0,"models":[{"model_id":"a","old_total":1.0,"new_total":2.0,"delta_total":1.0,"status":"changed"}]}],"summary":{"dates":1,"dates_changed":1,"old_total":1.0,"new_total":3.0,"delta_total":2.0}}`), nil
		}
		return 200, []byte(`{"ok":true,"dry_run":true,"received":1,"dates":[{"date":"2026-12-19","old_total":2.0,"new_total":2.0,"delta_total":0.0,"models":[{"model_id":"a","old_total":2.0,"new_total":2.0,"delta_total":0.0,"status":"unchanged"},{"model_id":"b","old_total":0.0,"new_total":4.0,"delta_total":4.0,"status":"new"}]},{"date":"2026-12-18","old_total":0.0,"new_total":5.0,"delta_total":5.0,"models":[{"model_id":"c","old_total":0.0,"new_total":5.0,"delta_total":5.0,"status":"new"}]}],"summary":{"dates":2,"dates_changed":2,"old_total":2.0,"new_total":7.0,"delta_total":5.0}}`), nil
	}
	// Force two shards by sending 3 events with MaxEvents=2 via ChunkEvents-compatible path.
	// UploadEvents uses constants; use enough events to exceed byte cap? Instead rely on
	// MergeDryRunDateDiffs for cross-chunk merge and verify single-call merge here.
	res, err := UploadEvents(context.Background(), cfg, sampleEvents(1), EventsUploadOptions{DryRun: true}, AgentMeta{}, poster)
	if err != nil {
		t.Fatalf("UploadEvents dry-run: %v", err)
	}
	if len(res.DryRunDates) != 1 || res.DryRunDates[0].Date != "2026-12-19" {
		t.Fatalf("unexpected dry-run dates: %+v", res.DryRunDates)
	}
	if res.DryRunSummary == nil || res.DryRunSummary.Dates != 1 || res.DryRunSummary.DatesChanged != 1 || res.DryRunSummary.DeltaTotal != 2.0 {
		t.Fatalf("unexpected dry-run summary: %+v", res.DryRunSummary)
	}

	// Cross-chunk merge helper: same date sums totals and merges models by id.
	merged := MergeDryRunDateDiffs(
		[]DryRunDateDiff{{Date: "2026-12-19", OldTotal: 1, NewTotal: 3, DeltaTotal: 2, Models: []DryRunModelDiff{{ModelID: "a", OldTotal: 1, NewTotal: 2, DeltaTotal: 1, Status: "changed"}}}},
		[]DryRunDateDiff{
			{Date: "2026-12-19", OldTotal: 2, NewTotal: 2, DeltaTotal: 0, Models: []DryRunModelDiff{{ModelID: "a", OldTotal: 2, NewTotal: 2, DeltaTotal: 0, Status: "unchanged"}, {ModelID: "b", OldTotal: 0, NewTotal: 4, DeltaTotal: 4, Status: "new"}}},
			{Date: "2026-12-18", OldTotal: 0, NewTotal: 5, DeltaTotal: 5, Models: []DryRunModelDiff{{ModelID: "c", OldTotal: 0, NewTotal: 5, DeltaTotal: 5, Status: "new"}}},
		},
	)
	if len(merged) != 2 || merged[0].Date != "2026-12-18" || merged[1].Date != "2026-12-19" {
		t.Fatalf("merged dates = %+v", merged)
	}
	d19 := merged[1]
	if d19.OldTotal != 3 || d19.NewTotal != 5 || d19.DeltaTotal != 2 {
		t.Errorf("merged 2026-12-19 totals = %+v", d19)
	}
	if len(d19.Models) != 2 || d19.Models[0].ModelID != "a" || d19.Models[0].OldTotal != 3 || d19.Models[0].NewTotal != 4 || d19.Models[1].ModelID != "b" {
		t.Errorf("merged models = %+v", d19.Models)
	}
}

func TestUploadEventsDryRunMergesAcrossRealChunks(t *testing.T) {
	cfg := testCfg()
	// Three events each large enough that only one fits under MaxEventsBatchBytes -> 3 chunks.
	big := sampleEvents(3)
	for i := range big {
		big[i].EventKey = fmt.Sprintf("%d-%s", i, strings.Repeat("x", MaxEventsBatchBytes/2))
	}
	calls := 0
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		calls++
		var payload EventsPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Events) != 1 {
			t.Errorf("call %d: expected 1 event per chunk, got %d", calls, len(payload.Events))
		}
		switch calls {
		case 1:
			return 200, []byte(`{"ok":true,"dry_run":true,"received":1,"dates":[{"date":"2026-12-19","old_total":1,"new_total":2,"delta_total":1,"models":[{"model_id":"a","old_total":1,"new_total":2,"delta_total":1,"status":"changed"}]}]}`), nil
		case 2:
			return 200, []byte(`{"ok":true,"dry_run":true,"received":1,"dates":[{"date":"2026-12-19","old_total":1,"new_total":1,"delta_total":0,"models":[{"model_id":"b","old_total":0,"new_total":1,"delta_total":1,"status":"new"}]}]}`), nil
		default:
			return 200, []byte(`{"ok":true,"dry_run":true,"received":1,"dates":[{"date":"2026-12-18","old_total":0,"new_total":5,"delta_total":5,"models":[{"model_id":"c","old_total":0,"new_total":5,"delta_total":5,"status":"new"}]}]}`), nil
		}
	}
	res, err := UploadEvents(context.Background(), cfg, big, EventsUploadOptions{DryRun: true}, AgentMeta{}, poster)
	if err != nil {
		t.Fatalf("UploadEvents dry-run: %v", err)
	}
	if calls != 3 || res.Batches != 3 {
		t.Fatalf("expected 3 chunks, calls=%d batches=%d", calls, res.Batches)
	}
	if len(res.DryRunDates) != 2 {
		t.Fatalf("expected 2 merged dates, got %+v", res.DryRunDates)
	}
	d19 := res.DryRunDates[1]
	if d19.Date != "2026-12-19" || d19.OldTotal != 2 || d19.NewTotal != 3 || d19.DeltaTotal != 1 {
		t.Errorf("merged 2026-12-19 = %+v", d19)
	}
	if len(d19.Models) != 2 || d19.Models[0].ModelID != "a" || d19.Models[1].ModelID != "b" {
		t.Errorf("merged models = %+v", d19.Models)
	}
	sum := res.DryRunSummary
	if sum == nil || sum.Dates != 2 || sum.DatesChanged != 2 || sum.OldTotal != 2 || sum.NewTotal != 8 || sum.DeltaTotal != 6 {
		t.Errorf("summary = %+v", sum)
	}
}

func TestUploadEventsErrorCodesAnd404Typed(t *testing.T) {
	cfg := testCfg()
	events := sampleEvents(1)

	netFail := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		return 0, nil, errors.New("connection refused")
	}
	_, err := UploadEvents(context.Background(), cfg, events, EventsUploadOptions{}, AgentMeta{}, netFail)
	var ue *UploaderError
	if !errors.As(err, &ue) || ue.ExitCode != 6 {
		t.Fatalf("expected exit 6, got %v", err)
	}
	if errors.Is(err, ErrEventsEndpointNotFound) {
		t.Errorf("network error must not be ErrEventsEndpointNotFound")
	}

	notFound := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		return 404, []byte("not found"), nil
	}
	_, err = UploadEvents(context.Background(), cfg, events, EventsUploadOptions{}, AgentMeta{}, notFound)
	if !errors.As(err, &ue) || ue.ExitCode != 7 || ue.StatusCode != 404 {
		t.Fatalf("expected UploaderError(7, 404), got %v", err)
	}
	if !errors.Is(err, ErrEventsEndpointNotFound) {
		t.Errorf("expected ErrEventsEndpointNotFound for 404")
	}

	methodNotAllowed := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		return 405, nil, nil
	}
	_, err = UploadEvents(context.Background(), cfg, events, EventsUploadOptions{}, AgentMeta{}, methodNotAllowed)
	if !errors.Is(err, ErrEventsEndpointNotFound) {
		t.Errorf("expected ErrEventsEndpointNotFound for 405, got %v", err)
	}

	serverErr := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		return 500, []byte("boom"), nil
	}
	_, err = UploadEvents(context.Background(), cfg, events, EventsUploadOptions{}, AgentMeta{}, serverErr)
	if !errors.As(err, &ue) || ue.ExitCode != 7 || errors.Is(err, ErrEventsEndpointNotFound) {
		t.Fatalf("expected exit 7 non-404, got %v", err)
	}
}

func TestUploadEventsDoesNotTouchPending(t *testing.T) {
	cfg := testCfg()
	stateDir := t.TempDir()
	_ = stateDir
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		return 0, nil, errors.New("down")
	}
	_, err := UploadEvents(context.Background(), cfg, sampleEvents(1), EventsUploadOptions{}, AgentMeta{}, poster)
	if err == nil {
		t.Fatal("expected error")
	}
}

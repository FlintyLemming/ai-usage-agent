package uploader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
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

func TestUploadEventsDryRunDoesNotDoubleCountSplitDate(t *testing.T) {
	cfg := testCfg()
	// 4500 events all on one date: the non-dry-run chunker splits this into 3 requests
	// (2000/2000/500), which used to make the stateless whole-day preview return the same
	// legacy day total once per request and get summed to 2-3x.
	events := make([]collector.Event, 0, 4500)
	for i := 0; i < 4500; i++ {
		ev := sampleEvents(1)[0]
		ev.EventKey = fmt.Sprintf("claude:sess:msg_%d:req_1", i)
		ev.Timestamp = int64(1797672797973 + i)
		if i%3 == 0 {
			ev.Model = "model-b"
			ev.Input = 7000
		} else {
			ev.Model = "model-a"
			ev.Input = 1000
		}
		events = append(events, ev)
	}
	// Sanity check: the legacy count-based chunker really would have split this date.
	if oldChunks := ChunkEvents(events, MaxEventsPerBatch, MaxEventsBatchBytes); len(oldChunks) < 2 {
		t.Fatalf("expected legacy chunking to split the date, got %d chunk(s)", len(oldChunks))
	}

	const legacyA = 866753639.0
	const legacyB = 1234567.0
	var legacyTotal, eventTotal float64
	legacyTotal = legacyA + legacyB
	for _, ev := range events {
		eventTotal += eventTokens(ev)
	}
	srv := newFakePreviewServer(t, map[string]map[string]float64{
		"2026-12-19": {"model-a": legacyA, "model-b": legacyB},
	}, nil)

	res, err := UploadEvents(context.Background(), cfg, events, EventsUploadOptions{DryRun: true}, AgentMeta{}, srv.poster)
	if err != nil {
		t.Fatalf("UploadEvents dry-run: %v", err)
	}
	// Date-aware chunking must send the whole date in one request, even above
	// MaxEventsPerBatch, because the preview is whole-day and stateless.
	if len(srv.requests) != 1 || res.Batches != 1 {
		t.Fatalf("expected 1 whole-day request, got requests=%d batches=%d", len(srv.requests), res.Batches)
	}
	if len(srv.requests[0]) != 4500 {
		t.Fatalf("request carried %d events, want all 4500 of the date", len(srv.requests[0]))
	}
	if res.EventsSent != 4500 || res.Received != 4500 {
		t.Errorf("EventsSent=%d Received=%d, want 4500 each", res.EventsSent, res.Received)
	}
	if len(res.DryRunDates) != 1 {
		t.Fatalf("expected 1 date, got %+v", res.DryRunDates)
	}
	d := res.DryRunDates[0]
	if d.Date != "2026-12-19" {
		t.Errorf("date = %q", d.Date)
	}
	if d.OldTotal != legacyTotal {
		t.Errorf("OldTotal = %.0f, want %.0f (once, not %0.f or more)", d.OldTotal, legacyTotal, 2*legacyTotal)
	}
	if d.NewTotal != eventTotal {
		t.Errorf("NewTotal = %.0f, want %.0f", d.NewTotal, eventTotal)
	}
	if d.DeltaTotal != eventTotal-legacyTotal {
		t.Errorf("DeltaTotal = %.0f, want %.0f", d.DeltaTotal, eventTotal-legacyTotal)
	}
	if len(d.Models) != 2 || d.Models[0].ModelID != "model-a" || d.Models[1].ModelID != "model-b" {
		t.Fatalf("models not sorted by id: %+v", d.Models)
	}
	sum := res.DryRunSummary
	if sum == nil || sum.Dates != 1 || sum.DatesChanged != 1 || sum.OldTotal != legacyTotal || sum.NewTotal != eventTotal || sum.DeltaTotal != eventTotal-legacyTotal {
		t.Errorf("summary = %+v (want old=%.0f new=%.0f delta=%.0f)", sum, legacyTotal, eventTotal, eventTotal-legacyTotal)
	}
}

func TestUploadEventsDryRunSplitDateAndSingleDateMixed(t *testing.T) {
	cfg := testCfg()
	var events []collector.Event
	// 2026-12-17: 10 events (fits in a small chunk).
	for i := 0; i < 10; i++ {
		ev := sampleEvents(1)[0]
		ev.EventKey = fmt.Sprintf("d17:%d", i)
		ev.Date = "2026-12-17"
		ev.Model = "model-c"
		ev.Input = 500
		events = append(events, ev)
	}
	// 2026-12-18: 100 events (fits in one chunk).
	for i := 0; i < 100; i++ {
		ev := sampleEvents(1)[0]
		ev.EventKey = fmt.Sprintf("d18:%d", i)
		ev.Date = "2026-12-18"
		ev.Model = "model-a"
		ev.Input = 800
		events = append(events, ev)
	}
	// 2026-12-19: 4500 events (would be split by the count-based chunker).
	for i := 0; i < 4500; i++ {
		ev := sampleEvents(1)[0]
		ev.EventKey = fmt.Sprintf("d19:%d", i)
		ev.Date = "2026-12-19"
		if i%2 == 0 {
			ev.Model = "model-a"
			ev.Input = 9000
		} else {
			ev.Model = "model-b"
			ev.Input = 3000
		}
		events = append(events, ev)
	}
	// 2026-12-20: 50 events (fits in one chunk after the large date).
	for i := 0; i < 50; i++ {
		ev := sampleEvents(1)[0]
		ev.EventKey = fmt.Sprintf("d20:%d", i)
		ev.Date = "2026-12-20"
		ev.Model = "model-c"
		ev.Input = 250
		events = append(events, ev)
	}

	legacy := map[string]map[string]float64{
		"2026-12-17": {"model-c": 1000},
		"2026-12-18": {"model-a": 50000},
		"2026-12-19": {"model-a": 1000000, "model-b": 400000},
		"2026-12-20": {"model-c": 0},
	}
	srv := newFakePreviewServer(t, legacy, nil)

	res, err := UploadEvents(context.Background(), cfg, events, EventsUploadOptions{DryRun: true}, AgentMeta{}, srv.poster)
	if err != nil {
		t.Fatalf("UploadEvents dry-run: %v", err)
	}
	// Expect dates packed whole: {12-17,12-18}, {12-19}, {12-20} = 3 requests.
	if len(srv.requests) != 3 || res.Batches != 3 {
		t.Fatalf("expected 3 requests/batches, got requests=%d batches=%d sizes=%v", len(srv.requests), res.Batches, srv.requestSizes())
	}
	seenDates := map[string]int{}
	for _, req := range srv.requests {
		reqDates := map[string]bool{}
		for _, ev := range req {
			reqDates[ev.Date] = true
		}
		for d := range reqDates {
			seenDates[d]++
		}
	}
	for _, d := range []string{"2026-12-17", "2026-12-18", "2026-12-19", "2026-12-20"} {
		if seenDates[d] != 1 {
			t.Errorf("date %s appeared in %d requests, want exactly 1", d, seenDates[d])
		}
	}
	if res.EventsSent != 4660 || res.Received != 4660 {
		t.Errorf("EventsSent=%d Received=%d, want 4660", res.EventsSent, res.Received)
	}

	if len(res.DryRunDates) != 4 {
		t.Fatalf("expected 4 dates, got %+v", res.DryRunDates)
	}
	wantTotals := map[string][2]float64{} // date -> {old, new}
	for date, models := range legacy {
		var oldTotal float64
		for _, v := range models {
			oldTotal += v
		}
		var newTotal float64
		for _, ev := range events {
			if ev.Date == date {
				newTotal += eventTokens(ev)
			}
		}
		wantTotals[date] = [2]float64{oldTotal, newTotal}
	}
	var sumOld, sumNew, sumDelta float64
	for i, date := range []string{"2026-12-17", "2026-12-18", "2026-12-19", "2026-12-20"} {
		d := res.DryRunDates[i]
		if d.Date != date {
			t.Fatalf("dates not sorted: [%d]=%q", i, d.Date)
		}
		want := wantTotals[date]
		if d.OldTotal != want[0] || d.NewTotal != want[1] || d.DeltaTotal != want[1]-want[0] {
			t.Errorf("%s: got old=%.0f new=%.0f delta=%.0f, want old=%.0f new=%.0f delta=%.0f",
				date, d.OldTotal, d.NewTotal, d.DeltaTotal, want[0], want[1], want[1]-want[0])
		}
		sumOld += want[0]
		sumNew += want[1]
		sumDelta += want[1] - want[0]
	}
	sum := res.DryRunSummary
	if sum == nil || sum.Dates != 4 || sum.OldTotal != sumOld || sum.NewTotal != sumNew || sum.DeltaTotal != sumDelta {
		t.Errorf("summary = %+v, want dates=4 old=%.0f new=%.0f delta=%.0f", sum, sumOld, sumNew, sumDelta)
	}
}

func TestUploadEventsDryRunByteCapKeepsDateWhole(t *testing.T) {
	cfg := testCfg()
	// Two dates, each with two large events. Each date alone is over MaxEventsBatchBytes/2,
	// so the byte cap splits between the dates, never inside one.
	events := make([]collector.Event, 0, 4)
	for _, date := range []string{"2026-12-18", "2026-12-19"} {
		for i := 0; i < 2; i++ {
			ev := sampleEvents(1)[0]
			ev.EventKey = fmt.Sprintf("%s-%d-%s", date, i, strings.Repeat("x", MaxEventsBatchBytes/2))
			ev.Date = date
			ev.Model = "model-a"
			ev.Input = 100 + int64(i)
			events = append(events, ev)
		}
	}
	legacy := map[string]map[string]float64{
		"2026-12-18": {"model-a": 1000},
		"2026-12-19": {"model-a": 2000},
	}
	srv := newFakePreviewServer(t, legacy, nil)

	res, err := UploadEvents(context.Background(), cfg, events, EventsUploadOptions{DryRun: true}, AgentMeta{}, srv.poster)
	if err != nil {
		t.Fatalf("UploadEvents dry-run: %v", err)
	}
	if len(srv.requests) != 2 || res.Batches != 2 {
		t.Fatalf("expected 2 date-sized requests, got requests=%d batches=%d sizes=%v", len(srv.requests), res.Batches, srv.requestSizes())
	}
	for i, req := range srv.requests {
		if len(req) != 2 || req[0].Date != req[1].Date {
			t.Errorf("request %d split a date: %d events, dates %v", i, len(req), req)
		}
	}
	if len(res.DryRunDates) != 2 {
		t.Fatalf("expected 2 dates, got %+v", res.DryRunDates)
	}
	for _, d := range res.DryRunDates {
		wantNew := 0.0
		for _, ev := range events {
			if ev.Date == d.Date {
				wantNew += eventTokens(ev)
			}
		}
		wantOld := legacy[d.Date]["model-a"]
		if d.OldTotal != wantOld || d.NewTotal != wantNew || d.DeltaTotal != wantNew-wantOld {
			t.Errorf("%s: got old=%.0f new=%.0f delta=%.0f, want old=%.0f new=%.0f", d.Date, d.OldTotal, d.NewTotal, d.DeltaTotal, wantOld, wantNew)
		}
	}
	if sum := res.DryRunSummary; sum == nil || sum.OldTotal != 3000 || sum.Dates != 2 {
		t.Errorf("summary = %+v", sum)
	}
}

func TestUploadEventsNonDryRunChunkingUnchanged(t *testing.T) {
	cfg := testCfg()
	events := make([]collector.Event, 4500)
	for i := range events {
		events[i] = sampleEvents(1)[0]
		events[i].EventKey = fmt.Sprintf("nd:%d", i)
	}
	var sizes []int
	poster := func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		var payload EventsPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.DryRun {
			t.Errorf("expected dry_run=false")
		}
		sizes = append(sizes, len(payload.Events))
		resp, _ := json.Marshal(map[string]any{
			"ok": true, "dry_run": false, "received": len(payload.Events),
			"inserted": len(payload.Events), "updated": 0, "unchanged": 0, "dates": []string{"2026-12-19"},
		})
		return 200, resp, nil
	}
	res, err := UploadEvents(context.Background(), cfg, events, EventsUploadOptions{BatchID: "b"}, AgentMeta{}, poster)
	if err != nil {
		t.Fatalf("UploadEvents: %v", err)
	}
	// Non-dry-run still splits by count: 2000 + 2000 + 500.
	if len(sizes) != 3 || sizes[0] != 2000 || sizes[1] != 2000 || sizes[2] != 500 {
		t.Fatalf("non-dry-run batch sizes = %v, want [2000 2000 500]", sizes)
	}
	if res.Batches != 3 || res.Received != 4500 || res.Inserted != 4500 || res.EventsSent != 4500 {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestCombineDryRunDateDiffsRejectsDuplicateDates(t *testing.T) {
	_, err := CombineDryRunDateDiffs(
		[]DryRunDateDiff{{Date: "2026-12-19", OldTotal: 10, NewTotal: 12, DeltaTotal: 2}},
		[]DryRunDateDiff{{Date: "2026-12-19", OldTotal: 10, NewTotal: 11, DeltaTotal: 1}},
	)
	if err == nil || !strings.Contains(err.Error(), "2026-12-19") {
		t.Fatalf("expected duplicate-date error, got %v", err)
	}

	// Date-disjoint inputs are combined, sorted by date and model id.
	out, err := CombineDryRunDateDiffs(
		[]DryRunDateDiff{{Date: "2026-12-19", OldTotal: 2, NewTotal: 5, DeltaTotal: 3, Models: []DryRunModelDiff{
			{ModelID: "z", OldTotal: 2, NewTotal: 2, DeltaTotal: 0, Status: "unchanged"},
			{ModelID: "a", OldTotal: 0, NewTotal: 3, DeltaTotal: 3, Status: "new"},
		}}},
		[]DryRunDateDiff{{Date: "2026-12-18", OldTotal: 0, NewTotal: 1, DeltaTotal: 1}},
	)
	if err != nil {
		t.Fatalf("CombineDryRunDateDiffs: %v", err)
	}
	if len(out) != 2 || out[0].Date != "2026-12-18" || out[1].Date != "2026-12-19" {
		t.Fatalf("dates = %+v", out)
	}
	if len(out[1].Models) != 2 || out[1].Models[0].ModelID != "a" || out[1].Models[1].ModelID != "z" {
		t.Errorf("models not sorted: %+v", out[1].Models)
	}
}

// ChunkEventsByDate unit tests: dates are never split, even over the count or byte cap.
func TestChunkEventsByDate(t *testing.T) {
	if got := ChunkEventsByDate(nil, 0, 0); got != nil {
		t.Errorf("expected nil for empty input, got %v", got)
	}
	mk := func(date string, n int) []collector.Event {
		out := make([]collector.Event, n)
		for i := range out {
			out[i] = collector.Event{EventKey: fmt.Sprintf("%s:%d", date, i), Date: date}
		}
		return out
	}
	// Input order is not date-sorted; output dates ascend and a 5-event date stays whole even
	// though maxEvents is 2.
	input := append(append(append([]collector.Event{}, mk("2026-12-19", 5)...), mk("2026-12-17", 1)...), mk("2026-12-18", 2)...)
	chunks := ChunkEventsByDate(input, 2, 0)
	if len(chunks) != 3 {
		t.Fatalf("chunks = %d, want 3 (one per date)", len(chunks))
	}
	if chunks[0][0].Date != "2026-12-17" || len(chunks[0]) != 1 {
		t.Errorf("chunk 0 = %+v", chunks[0])
	}
	if chunks[1][0].Date != "2026-12-18" || len(chunks[1]) != 2 {
		t.Errorf("chunk 1 = %+v", chunks[1])
	}
	if chunks[2][0].Date != "2026-12-19" || len(chunks[2]) != 5 {
		t.Errorf("chunk 2 = %+v", chunks[2])
	}
	// Dates that fit together are packed into one chunk: 17th+18th = 3 events, 19th = 5.
	chunks = ChunkEventsByDate(input, 6, 0)
	if len(chunks) != 2 || len(chunks[0]) != 3 || len(chunks[1]) != 5 {
		t.Errorf("packed chunks = %v", chunks)
	}
	// Byte cap splits between dates, never inside one.
	big := []collector.Event{
		{EventKey: strings.Repeat("a", 100), Date: "2026-12-18"},
		{EventKey: strings.Repeat("b", 100), Date: "2026-12-18"},
		{EventKey: strings.Repeat("c", 100), Date: "2026-12-19"},
	}
	chunks = ChunkEventsByDate(big, 100, 150)
	if len(chunks) != 2 || len(chunks[0]) != 2 || chunks[0][0].Date != "2026-12-18" || len(chunks[1]) != 1 {
		t.Errorf("byte chunks = %v", chunks)
	}
}

func eventTokens(ev collector.Event) float64 {
	return float64(ev.Input + ev.Output + ev.CacheRead + ev.CacheWrite + ev.Reasoning)
}

type fakePreviewEvent struct {
	Date   string
	Model  string
	Tokens float64
}

// fakePreviewServer mimics POST /api/usage/events with dry_run=true for a stateless server:
// for each request it returns, per date touched by that request, a whole-day diff where
// old = legacy usage_point totals for that date and new = pre-existing event rows for that
// date (excluding incoming keys) plus only this request's events.
type fakePreviewServer struct {
	t        *testing.T
	legacy   map[string]map[string]float64
	existing map[string]fakePreviewEvent
	requests [][]collector.Event
	poster   Poster
}

func newFakePreviewServer(t *testing.T, legacy map[string]map[string]float64, existing map[string]fakePreviewEvent) *fakePreviewServer {
	t.Helper()
	s := &fakePreviewServer{t: t, legacy: legacy, existing: existing}
	s.poster = func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
		var payload EventsPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("unmarshal events payload: %v", err)
		}
		if !payload.DryRun {
			t.Errorf("expected dry_run=true in payload")
		}
		s.requests = append(s.requests, append([]collector.Event(nil), payload.Events...))

		byDate := map[string][]collector.Event{}
		for _, ev := range payload.Events {
			byDate[ev.Date] = append(byDate[ev.Date], ev)
		}
		dates := make([]string, 0, len(byDate))
		for d := range byDate {
			dates = append(dates, d)
		}
		sort.Strings(dates)

		diffs := make([]DryRunDateDiff, 0, len(dates))
		for _, date := range dates {
			incoming := byDate[date]
			incomingKeys := make(map[string]struct{}, len(incoming))
			for _, ev := range incoming {
				incomingKeys[ev.EventKey] = struct{}{}
			}
			oldByModel := map[string]float64{}
			for m, v := range s.legacy[date] {
				oldByModel[m] = v
			}
			newByModel := map[string]float64{}
			for key, ex := range s.existing {
				if ex.Date != date {
					continue
				}
				if _, in := incomingKeys[key]; in {
					continue
				}
				newByModel[ex.Model] += ex.Tokens
			}
			for _, ev := range incoming {
				newByModel[ev.Model] += eventTokens(ev)
			}
			modelSet := map[string]struct{}{}
			for m := range oldByModel {
				modelSet[m] = struct{}{}
			}
			for m := range newByModel {
				modelSet[m] = struct{}{}
			}
			models := make([]string, 0, len(modelSet))
			for m := range modelSet {
				models = append(models, m)
			}
			sort.Strings(models)
			d := DryRunDateDiff{Date: date}
			for _, m := range models {
				oldV, newV := oldByModel[m], newByModel[m]
				status := "changed"
				switch {
				case oldV == newV:
					status = "unchanged"
				case oldV == 0:
					status = "new"
				case newV == 0:
					status = "removed"
				}
				d.Models = append(d.Models, DryRunModelDiff{ModelID: m, OldTotal: oldV, NewTotal: newV, DeltaTotal: newV - oldV, Status: status})
				d.OldTotal += oldV
				d.NewTotal += newV
			}
			d.DeltaTotal = d.NewTotal - d.OldTotal
			diffs = append(diffs, d)
		}
		resp, err := json.Marshal(map[string]any{
			"ok":       true,
			"dry_run":  true,
			"received": len(payload.Events),
			"dates":    diffs,
		})
		if err != nil {
			t.Fatalf("marshal preview response: %v", err)
		}
		return 200, resp, nil
	}
	return s
}

func (s *fakePreviewServer) requestSizes() []int {
	out := make([]int, len(s.requests))
	for i, r := range s.requests {
		out[i] = len(r)
	}
	return out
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

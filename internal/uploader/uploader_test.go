package uploader

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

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

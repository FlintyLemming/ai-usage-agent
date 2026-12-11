package uploader

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/mapper"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
	"github.com/FlintyLemming/ai-usage-agent/internal/version"
)

// UploaderError represents an HTTP upload failure.
// ExitCode 6 = unreachable/timeout, 7 = non-2xx HTTP response.
type UploaderError struct {
	Message  string
	ExitCode int
}

func (e *UploaderError) Error() string {
	return e.Message
}

// AgentMeta carries agent/tokscale version and platform info attached to each upload.
type AgentMeta struct {
	AgentVersion    string
	TokscaleVersion string
	AgentPlatform   string
}

// Payload is the JSON body sent to POST /api/usage/report.
type Payload struct {
	SourceID        string         `json:"source_id"`
	ReportedAt      string         `json:"reported_at"`
	Points          []mapper.Point `json:"points"`
	AgentVersion    string         `json:"agent_version,omitempty"`
	TokscaleVersion string         `json:"tokscale_version,omitempty"`
	AgentPlatform   string         `json:"agent_platform,omitempty"`
}

// UpdateHint is the optional server-driven update directive returned in 2xx responses.
type UpdateHint struct {
	AgentVersion    string `json:"agent_version,omitempty"`
	TokscaleVersion string `json:"tokscale_version,omitempty"`
	ManifestURL     string `json:"manifest_url,omitempty"`
}

type reportResponse struct {
	Update *UpdateHint `json:"update,omitempty"`
}

// UploadResult summarizes a successful upload and any server update hint.
type UploadResult struct {
	PointsSent int
	Update     *UpdateHint
}

// Poster performs an HTTP POST and returns (statusCode, responseBody, error).
// A non-nil error indicates network/timeout unreachability (exit code 6).
type Poster func(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error)

// BuildPayload constructs a report Payload ensuring Points is a non-nil JSON array.
func BuildPayload(cfg *config.Config, points []mapper.Point, reportedAt string, meta AgentMeta) Payload {
	if points == nil {
		points = []mapper.Point{}
	}
	return Payload{
		SourceID:        cfg.SourceID,
		ReportedAt:      reportedAt,
		Points:          points,
		AgentVersion:    meta.AgentVersion,
		TokscaleVersion: meta.TokscaleVersion,
		AgentPlatform:   meta.AgentPlatform,
	}
}

// BuildHeaders creates the standard HTTP headers for POST /api/usage/report.
func BuildHeaders(cfg *config.Config, meta AgentMeta) http.Header {
	agentVer := meta.AgentVersion
	if agentVer == "" {
		agentVer = version.Version
	}
	plat := meta.AgentPlatform
	if plat == "" {
		plat = version.Platform()
	}

	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", fmt.Sprintf("ai-usage-reporter/%s (%s)", agentVer, plat))
	h.Set("X-Agent-Version", agentVer)
	if meta.TokscaleVersion != "" {
		h.Set("X-Tokscale-Version", meta.TokscaleVersion)
	}
	h.Set("X-Agent-Platform", plat)
	if cfg.AuthToken != nil && *cfg.AuthToken != "" {
		h.Set("Authorization", "Bearer "+*cfg.AuthToken)
	}
	return h
}

func defaultPoster(ctx context.Context, url string, body []byte, headers http.Header, timeout time.Duration) (int, []byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, respBody, nil
}

// PostRaw POSTs an already-encoded JSON payload to insight and returns the response body.
func PostRaw(ctx context.Context, cfg *config.Config, body []byte, meta AgentMeta, poster Poster) ([]byte, error) {
	if poster == nil {
		poster = defaultPoster
	}
	headers := BuildHeaders(cfg, meta)
	timeout := time.Duration(cfg.RequestTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultRequestTimeoutSeconds) * time.Second
	}
	status, respBody, err := poster(ctx, cfg.ReportURL(), body, headers, timeout)
	if err != nil {
		return nil, &UploaderError{
			Message:  fmt.Sprintf("insight unreachable: %v", err),
			ExitCode: 6,
		}
	}
	if status < 200 || status >= 300 {
		return nil, &UploaderError{
			Message:  fmt.Sprintf("insight returned HTTP %d", status),
			ExitCode: 7,
		}
	}
	return respBody, nil
}

// Upload replays a pending snapshot for the configured source first (preserving its older reported_at),
// then POSTs the fresh snapshot. On any failure, saves the fresh snapshot as
// pending.json and returns UploaderError. On success, deletes pending.json and
// returns the sent point count plus any optional update hint from the server.
func Upload(ctx context.Context, cfg *config.Config, points []mapper.Point, reportedAt, stateDir string, meta AgentMeta, poster Poster) (*UploadResult, error) {
	if meta.AgentVersion == "" {
		meta.AgentVersion = version.Version
	}
	if meta.AgentPlatform == "" {
		meta.AgentPlatform = version.Platform()
	}

	fresh := BuildPayload(cfg, points, reportedAt, meta)
	freshBytes, err := json.Marshal(fresh)
	if err != nil {
		return nil, &UploaderError{Message: fmt.Sprintf("marshal payload: %v", err), ExitCode: 7}
	}

	pending, _ := state.LoadPending(stateDir)
	var pendingIdentity struct {
		SourceID string `json:"source_id"`
	}
	if pending != nil && json.Unmarshal(pending, &pendingIdentity) == nil && pendingIdentity.SourceID == cfg.SourceID {
		if _, err := PostRaw(ctx, cfg, pending, meta, poster); err != nil {
			_, _ = state.SavePending(stateDir, freshBytes)
			return nil, err
		}
	}

	respBody, err := PostRaw(ctx, cfg, freshBytes, meta, poster)
	if err != nil {
		_, _ = state.SavePending(stateDir, freshBytes)
		return nil, err
	}

	_ = state.DeletePending(stateDir)

	var hint *UpdateHint
	if len(bytes.TrimSpace(respBody)) > 0 {
		var parsed reportResponse
		if err := json.Unmarshal(respBody, &parsed); err == nil && parsed.Update != nil {
			if parsed.Update.AgentVersion != "" || parsed.Update.TokscaleVersion != "" || parsed.Update.ManifestURL != "" {
				hint = parsed.Update
			}
		}
	}

	return &UploadResult{
		PointsSent: len(points),
		Update:     hint,
	}, nil
}

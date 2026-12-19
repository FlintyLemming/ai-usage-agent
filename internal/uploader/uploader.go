package uploader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	"github.com/FlintyLemming/ai-usage-agent/internal/collector"
	"github.com/FlintyLemming/ai-usage-agent/internal/config"
	"github.com/FlintyLemming/ai-usage-agent/internal/mapper"
	"github.com/FlintyLemming/ai-usage-agent/internal/state"
	"github.com/FlintyLemming/ai-usage-agent/internal/version"
)

// UploaderError represents an HTTP upload failure.
// ExitCode 6 = unreachable/timeout, 7 = non-2xx HTTP response.
type UploaderError struct {
	Message    string
	ExitCode   int
	StatusCode int   // HTTP status for non-2xx responses; 0 for network errors
	Cause      error // optional sentinel, e.g. ErrEventsEndpointNotFound
}

func (e *UploaderError) Error() string {
	return e.Message
}

func (e *UploaderError) Unwrap() error {
	return e.Cause
}

// ErrEventsEndpointNotFound is matched (via errors.Is) when the server does not
// expose POST /api/usage/events (HTTP 404 or 405), so callers can fall back to
// the legacy daily report path.
var ErrEventsEndpointNotFound = errors.New("events endpoint not found")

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

// EventsPayload is the JSON body sent to POST /api/usage/events.
type EventsPayload struct {
	SourceID        string            `json:"source_id"`
	Events          []collector.Event `json:"events"`
	AgentVersion    string            `json:"agent_version,omitempty"`
	TokscaleVersion string            `json:"tokscale_version,omitempty"`
	AgentPlatform   string            `json:"agent_platform,omitempty"`
	DryRun          bool              `json:"dry_run"`
	BatchID         string            `json:"batch_id,omitempty"`
}

// EventsUploadOptions controls event upload behaviour.
type EventsUploadOptions struct {
	DryRun  bool
	BatchID string
}

// DryRunModelDiff is one model line inside a dry-run date diff.
type DryRunModelDiff struct {
	ModelID    string  `json:"model_id"`
	OldTotal   float64 `json:"old_total"`
	NewTotal   float64 `json:"new_total"`
	DeltaTotal float64 `json:"delta_total"`
	Status     string  `json:"status"`
}

// DryRunDateDiff is one date's diff returned by a dry-run events request.
type DryRunDateDiff struct {
	Date       string            `json:"date"`
	OldTotal   float64           `json:"old_total"`
	NewTotal   float64           `json:"new_total"`
	DeltaTotal float64           `json:"delta_total"`
	Models     []DryRunModelDiff `json:"models"`
}

// DryRunSummary aggregates a dry-run diff across all dates/chunks.
type DryRunSummary struct {
	Dates        int     `json:"dates"`
	DatesChanged int     `json:"dates_changed"`
	OldTotal     float64 `json:"old_total"`
	NewTotal     float64 `json:"new_total"`
	DeltaTotal   float64 `json:"delta_total"`
}

// EventsUploadResult summarizes a (possibly chunked, possibly dry-run) events upload.
type EventsUploadResult struct {
	EventsSent int
	Received   int
	Inserted   int
	Updated    int
	Unchanged  int
	Batches    int
	Dates      []string
	Update     *UpdateHint

	DryRun        bool
	DryRunDates   []DryRunDateDiff
	DryRunSummary *DryRunSummary
}

type eventsResponse struct {
	OK        bool            `json:"ok"`
	DryRun    bool            `json:"dry_run"`
	BatchID   string          `json:"batch_id"`
	Received  int             `json:"received"`
	Inserted  int             `json:"inserted"`
	Updated   int             `json:"updated"`
	Unchanged int             `json:"unchanged"`
	Dates     json.RawMessage `json:"dates"`
	Summary   *DryRunSummary  `json:"summary"`
	Update    *UpdateHint     `json:"update"`
}

// MaxEventsPerBatch caps the number of events sent in a single POST.
const MaxEventsPerBatch = 2000

// MaxEventsBatchBytes caps the approximate JSON body size of a single POST.
const MaxEventsBatchBytes = 2 * 1024 * 1024

// BuildEventPayload constructs an EventsPayload ensuring Events is a non-nil JSON array.
func BuildEventPayload(cfg *config.Config, events []collector.Event, opts EventsUploadOptions, meta AgentMeta) EventsPayload {
	if events == nil {
		events = []collector.Event{}
	}
	return EventsPayload{
		SourceID:        cfg.SourceID,
		Events:          events,
		AgentVersion:    meta.AgentVersion,
		TokscaleVersion: meta.TokscaleVersion,
		AgentPlatform:   meta.AgentPlatform,
		DryRun:          opts.DryRun,
		BatchID:         opts.BatchID,
	}
}

// ChunkEvents splits events into batches bounded by maxEvents count and approx JSON bytes.
// Non-positive bounds fall back to MaxEventsPerBatch / MaxEventsBatchBytes. A single event
// larger than maxBytes is still emitted as its own batch.
func ChunkEvents(events []collector.Event, maxEvents, maxBytes int) [][]collector.Event {
	if maxEvents <= 0 {
		maxEvents = MaxEventsPerBatch
	}
	if maxBytes <= 0 {
		maxBytes = MaxEventsBatchBytes
	}
	if len(events) == 0 {
		return nil
	}
	var chunks [][]collector.Event
	var cur []collector.Event
	curBytes := 0
	for _, ev := range events {
		evBytes := len(mustEventJSON(ev)) + 1 // + comma
		if len(cur) > 0 && (len(cur) >= maxEvents || curBytes+evBytes > maxBytes) {
			chunks = append(chunks, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, ev)
		curBytes += evBytes
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

// ChunkEventsByDate groups events by their UTC+8 calendar date (Event.Date) and packs whole
// dates into batches without ever splitting one date across batches. Dates are emitted in
// ascending order and the input order is preserved within each date. Bounds are applied only
// between dates: a single date whose events exceed maxEvents or maxBytes is still emitted as
// one batch. This is required for dry-run previews, where the server is stateless and returns
// a whole-day diff for every date touched by a request, so splitting a date across requests
// would report that day's legacy total once per request. Non-positive bounds fall back to
// MaxEventsPerBatch / MaxEventsBatchBytes. Empty input returns nil.
func ChunkEventsByDate(events []collector.Event, maxEvents, maxBytes int) [][]collector.Event {
	if maxEvents <= 0 {
		maxEvents = MaxEventsPerBatch
	}
	if maxBytes <= 0 {
		maxBytes = MaxEventsBatchBytes
	}
	if len(events) == 0 {
		return nil
	}
	byDate := make(map[string][]collector.Event)
	for _, ev := range events {
		byDate[ev.Date] = append(byDate[ev.Date], ev)
	}
	dates := make([]string, 0, len(byDate))
	for d := range byDate {
		dates = append(dates, d)
	}
	sort.Strings(dates)

	var chunks [][]collector.Event
	var cur []collector.Event
	curBytes := 0
	for _, date := range dates {
		group := byDate[date]
		groupBytes := 0
		for _, ev := range group {
			groupBytes += len(mustEventJSON(ev)) + 1
		}
		if len(cur) > 0 && (len(cur)+len(group) > maxEvents || curBytes+groupBytes > maxBytes) {
			chunks = append(chunks, cur)
			cur = nil
			curBytes = 0
		}
		cur = append(cur, group...)
		curBytes += groupBytes
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

func mustEventJSON(ev collector.Event) []byte {
	b, err := json.Marshal(ev)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// UploadEvents posts events to <insight_url>/api/usage/events in sequential batches.
// Events are not queued to pending.json: the endpoint is idempotent on (source_id, eventKey),
// so a failed batch is simply re-sent on the next run. Non-dry-run uploads are chunked by
// count/bytes with ChunkEvents. When DryRun is true, batches are cut on date boundaries with
// ChunkEventsByDate so every date is previewed whole in exactly one request; per-date diffs
// are combined (never summed across requests for the same date) and no data is written.
func UploadEvents(ctx context.Context, cfg *config.Config, events []collector.Event, opts EventsUploadOptions, meta AgentMeta, poster Poster) (*EventsUploadResult, error) {
	if meta.AgentVersion == "" {
		meta.AgentVersion = version.Version
	}
	if meta.AgentPlatform == "" {
		meta.AgentPlatform = version.Platform()
	}
	if poster == nil {
		poster = defaultPoster
	}

	var chunks [][]collector.Event
	if opts.DryRun {
		// The server's dry-run preview is stateless and whole-day per touched date, so a
		// date must never be split across requests.
		chunks = ChunkEventsByDate(events, MaxEventsPerBatch, MaxEventsBatchBytes)
	} else {
		chunks = ChunkEvents(events, MaxEventsPerBatch, MaxEventsBatchBytes)
	}
	if len(chunks) == 0 {
		// Still post one empty batch so the server can return an update hint.
		chunks = [][]collector.Event{{}}
	}

	result := &EventsUploadResult{EventsSent: len(events), DryRun: opts.DryRun}
	dateSet := make(map[string]struct{})
	var dryRunDiffs []DryRunDateDiff
	var hint *UpdateHint

	for i, chunk := range chunks {
		batchID := opts.BatchID
		if batchID != "" && len(chunks) > 1 {
			batchID = fmt.Sprintf("%s-%d", opts.BatchID, i+1)
		}
		payload := BuildEventPayload(cfg, chunk, EventsUploadOptions{DryRun: opts.DryRun, BatchID: batchID}, meta)
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, &UploaderError{Message: fmt.Sprintf("marshal events payload: %v", err), ExitCode: 7}
		}

		respBody, err := postEventsRaw(ctx, cfg, body, meta, poster)
		if err != nil {
			return nil, err
		}
		result.Batches++

		var parsed eventsResponse
		if len(bytes.TrimSpace(respBody)) > 0 {
			if err := json.Unmarshal(respBody, &parsed); err != nil && opts.DryRun {
				return nil, &UploaderError{Message: fmt.Sprintf("parse events dry-run response: %v", err), ExitCode: 7}
			}
		}
		if parsed.Update != nil && (parsed.Update.AgentVersion != "" || parsed.Update.TokscaleVersion != "" || parsed.Update.ManifestURL != "") {
			hint = parsed.Update
		}

		if opts.DryRun {
			result.Received += parsed.Received
			var dates []DryRunDateDiff
			if len(parsed.Dates) > 0 {
				if err := json.Unmarshal(parsed.Dates, &dates); err != nil {
					return nil, &UploaderError{Message: fmt.Sprintf("parse events dry-run dates: %v", err), ExitCode: 7}
				}
			}
			dryRunDiffs = append(dryRunDiffs, dates...)
			continue
		}

		result.Received += parsed.Received
		result.Inserted += parsed.Inserted
		result.Updated += parsed.Updated
		result.Unchanged += parsed.Unchanged
		if len(parsed.Dates) > 0 {
			var chunkDates []string
			if err := json.Unmarshal(parsed.Dates, &chunkDates); err == nil {
				for _, d := range chunkDates {
					dateSet[d] = struct{}{}
				}
			}
		}
	}

	result.Update = hint
	if opts.DryRun {
		combined, err := CombineDryRunDateDiffs(dryRunDiffs)
		if err != nil {
			return nil, &UploaderError{Message: fmt.Sprintf("merge events dry-run dates: %v", err), ExitCode: 7}
		}
		result.DryRunDates = combined
		summary := &DryRunSummary{Dates: len(combined)}
		for _, d := range combined {
			summary.OldTotal += d.OldTotal
			summary.NewTotal += d.NewTotal
			summary.DeltaTotal += d.DeltaTotal
			if dryRunDateChanged(d) {
				summary.DatesChanged++
			}
		}
		result.DryRunSummary = summary
	} else {
		dates := make([]string, 0, len(dateSet))
		for d := range dateSet {
			dates = append(dates, d)
		}
		sort.Strings(dates)
		result.Dates = dates
	}
	return result, nil
}

func postEventsRaw(ctx context.Context, cfg *config.Config, body []byte, meta AgentMeta, poster Poster) ([]byte, error) {
	headers := BuildHeaders(cfg, meta)
	timeout := time.Duration(cfg.RequestTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(config.DefaultRequestTimeoutSeconds) * time.Second
	}
	status, respBody, err := poster(ctx, cfg.EventsURL(), body, headers, timeout)
	if err != nil {
		return nil, &UploaderError{
			Message:  fmt.Sprintf("insight unreachable: %v", err),
			ExitCode: 6,
		}
	}
	if status < 200 || status >= 300 {
		ue := &UploaderError{
			Message:    fmt.Sprintf("insight events endpoint returned HTTP %d", status),
			ExitCode:   7,
			StatusCode: status,
		}
		if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
			ue.Cause = ErrEventsEndpointNotFound
			ue.Message = fmt.Sprintf("insight events endpoint not found (HTTP %d)", status)
		}
		return nil, ue
	}
	return respBody, nil
}

// CombineDryRunDateDiffs combines whole-day per-date diffs from date-disjoint dry-run
// requests, returning dates sorted ascending with models sorted by model_id.
//
// Contract: every input diff must be a complete whole-day diff for its date, and each date
// may appear at most once across all lists. Dry-run requests are sent with complete days
// (see ChunkEventsByDate) and the server's preview is stateless: it returns the whole-day
// old/new totals for every date touched by a request. Adding two diffs for the same date
// would therefore count that day's legacy total (and new total) more than once, so duplicate
// dates are rejected with an error rather than summed.
func CombineDryRunDateDiffs(lists ...[]DryRunDateDiff) ([]DryRunDateDiff, error) {
	byDate := make(map[string]DryRunDateDiff)
	for _, list := range lists {
		for _, d := range list {
			if _, dup := byDate[d.Date]; dup {
				return nil, fmt.Errorf("duplicate dry-run date %q across requests; refusing to sum whole-day diffs", d.Date)
			}
			cp := d
			cp.Models = append([]DryRunModelDiff(nil), d.Models...)
			sort.Slice(cp.Models, func(i, j int) bool { return cp.Models[i].ModelID < cp.Models[j].ModelID })
			byDate[d.Date] = cp
		}
	}
	combined := make([]DryRunDateDiff, 0, len(byDate))
	for _, d := range byDate {
		combined = append(combined, d)
	}
	sort.Slice(combined, func(i, j int) bool { return combined[i].Date < combined[j].Date })
	return combined, nil
}

// DryRunDateChanged reports whether a combined date diff contains any change.
func DryRunDateChanged(d DryRunDateDiff) bool {
	return dryRunDateChanged(d)
}

func dryRunDateChanged(d DryRunDateDiff) bool {
	if d.OldTotal != d.NewTotal || d.DeltaTotal != 0 {
		return true
	}
	for _, m := range d.Models {
		if m.Status != "unchanged" {
			return true
		}
	}
	return false
}

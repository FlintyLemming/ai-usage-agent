package mapper

import (
	"encoding/json"
	"testing"
)

const sampleTokscaleJSON = `{
  "meta": {"generatedAt": "2026-07-02T14:00:00+08:00", "version": "0.4.0"},
  "summary": {"totalTokens": 4160000, "totalCost": 12.34, "models": ["glm-5.2", "claude-sonnet-4-5"], "clients": ["zcode", "opencode"]},
  "contributions": [
    {
      "date": "2026-07-02",
      "totals": {"tokens": 2090000, "cost": 6.17, "messages": 120},
      "clients": [
        {"client": "zcode", "modelId": "glm-5.2", "providerId": "zhipu", "tokens": {"input": 1200000, "output": 450000, "cacheRead": 80000, "cacheWrite": 0, "reasoning": 1000}, "cost": 3.50, "messages": 70},
        {"client": "opencode", "modelId": "glm-5.2", "providerId": "zhipu", "tokens": {"input": 300000, "output": 140000, "cacheRead": 20000, "cacheWrite": 0, "reasoning": 500}, "cost": 1.67, "messages": 50},
        {"client": "zcode", "modelId": "claude-sonnet-4-5", "providerId": "anthropic", "tokens": {"input": 80000, "output": 30000, "cacheRead": 0, "cacheWrite": 0, "reasoning": 0}, "cost": 2.00, "messages": 20}
      ],
      "activeTimeMs": 5400000
    },
    {
      "date": "2026-07-01",
      "clients": [
        {"client": "zcode", "modelId": "glm-5.2", "providerId": "zhipu", "tokens": {"input": 980000, "output": 410000, "cacheRead": 0, "cacheWrite": 0, "reasoning": 250}}
      ]
    }
  ]
}`

func TestMapPointsMergesAcrossClients(t *testing.T) {
	var doc TokscaleDocument
	if err := json.Unmarshal([]byte(sampleTokscaleJSON), &doc); err != nil {
		t.Fatal(err)
	}
	pts := MapPoints(&doc)
	if len(pts) != 3 {
		t.Fatalf("expected 3 points, got %d: %+v", len(pts), pts)
	}

	p0 := pts[0]
	if p0.Date != "2026-07-02" || p0.ModelID != "glm-5.2" {
		t.Fatalf("unexpected first point: %+v", p0)
	}
	if p0.InputTokens != 1500000 || p0.OutputTokens != 590000 || p0.CacheReadTokens != 100000 ||
		p0.CacheWriteTokens != 0 || p0.ReasoningTokens != 1500 {
		t.Fatalf("unexpected merged totals: %+v", p0)
	}

	// Check JSON keys strictly match the 7 insight fields.
	b, err := json.Marshal(p0)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	if len(raw) != 7 {
		t.Errorf("expected 7 JSON keys, got %d: %v", len(raw), raw)
	}
}

func TestMapPointsEmptyAndMissingFields(t *testing.T) {
	empty := MapPoints(&TokscaleDocument{})
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}
	b, _ := json.Marshal(empty)
	if string(b) != "[]" {
		t.Errorf("expected [] JSON, got %s", b)
	}

	doc := &TokscaleDocument{
		Contributions: []TokscaleContribution{
			{Date: "", Clients: []TokscaleClient{{ModelID: "m1", Tokens: &TokscaleTokens{Input: 10}}}},
			{Date: "2026-07-02", Clients: []TokscaleClient{
				{ModelID: "", Tokens: &TokscaleTokens{Input: 10}},
				{ModelID: "glm-5.2", Tokens: nil},
				{ModelID: "claude-sonnet-4-5", Tokens: &TokscaleTokens{Output: 100}},
			}},
		},
	}
	pts := MapPoints(doc)
	if len(pts) != 2 {
		t.Fatalf("expected 2 points, got %+v", pts)
	}
	if pts[0].InputTokens != 0 || pts[0].OutputTokens != 0 {
		t.Errorf("expected zero tokens for nil tokens struct: %+v", pts[0])
	}
	if pts[1].InputTokens != 0 || pts[1].OutputTokens != 100 {
		t.Errorf("unexpected second point: %+v", pts[1])
	}
}

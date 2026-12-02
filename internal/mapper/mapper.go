package mapper

// TokscaleDocument represents the relevant fields of `tokscale graph` JSON output.
type TokscaleDocument struct {
	Meta          *TokscaleMeta          `json:"meta"`
	Contributions []TokscaleContribution `json:"contributions"`
}

// TokscaleMeta captures optional metadata from tokscale graph JSON.
type TokscaleMeta struct {
	GeneratedAt string `json:"generatedAt"`
	Version     string `json:"version"`
}

// TokscaleContribution is a single local day bucket from tokscale graph.
type TokscaleContribution struct {
	Date    string           `json:"date"`
	Clients []TokscaleClient `json:"clients"`
}

// TokscaleClient is one client's per-model usage within a day.
type TokscaleClient struct {
	Client     string          `json:"client"`
	ModelID    string          `json:"modelId"`
	ProviderID string          `json:"providerId"`
	Tokens     *TokscaleTokens `json:"tokens"`
}

// TokscaleTokens holds the five mutually exclusive token categories emitted by tokscale.
type TokscaleTokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	Reasoning  int64 `json:"reasoning"`
}

// Point is one daily per-model usage record expected by ai-plan-insight.
type Point struct {
	Date             string `json:"date"`
	ModelID          string `json:"model_id"`
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	ReasoningTokens  int64  `json:"reasoning_tokens"`
}

type pointKey struct {
	date    string
	modelID string
}

// MapPoints flattens tokscale contributions into insight points, merging
// duplicate (date, model_id) entries across clients by summing all five token
// categories while preserving first-seen ordering.
func MapPoints(doc *TokscaleDocument) []Point {
	if doc == nil || len(doc.Contributions) == 0 {
		return []Point{}
	}
	index := make(map[pointKey]int)
	points := make([]Point, 0)

	for _, day := range doc.Contributions {
		if day.Date == "" {
			continue
		}
		for _, src := range day.Clients {
			if src.ModelID == "" {
				continue
			}
			var inTok, outTok, cacheRead, cacheWrite, reasoning int64
			if src.Tokens != nil {
				inTok = src.Tokens.Input
				outTok = src.Tokens.Output
				cacheRead = src.Tokens.CacheRead
				cacheWrite = src.Tokens.CacheWrite
				reasoning = src.Tokens.Reasoning
			}
			key := pointKey{date: day.Date, modelID: src.ModelID}
			if idx, ok := index[key]; ok {
				points[idx].InputTokens += inTok
				points[idx].OutputTokens += outTok
				points[idx].CacheReadTokens += cacheRead
				points[idx].CacheWriteTokens += cacheWrite
				points[idx].ReasoningTokens += reasoning
			} else {
				index[key] = len(points)
				points = append(points, Point{
					Date:             day.Date,
					ModelID:          src.ModelID,
					InputTokens:      inTok,
					OutputTokens:     outTok,
					CacheReadTokens:  cacheRead,
					CacheWriteTokens: cacheWrite,
					ReasoningTokens:  reasoning,
				})
			}
		}
	}
	return points
}

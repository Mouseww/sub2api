package websearch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	searxngProviderName = "searxng"
	searxngMaxResults   = 20
)

// SearXNGProvider implements web search via a self-hosted SearXNG instance.
// The "API key" field is repurposed to store the instance base URL
// (e.g. https://searxng.example.com). No authentication is required.
type SearXNGProvider struct {
	baseURL    string // e.g. "https://searxng.example.com"
	httpClient *http.Client
}

// NewSearXNGProvider creates a SearXNG provider.
// baseURL is the SearXNG instance root URL (stored in the APIKey field of ProviderConfig).
func NewSearXNGProvider(baseURL string, httpClient *http.Client) *SearXNGProvider {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &SearXNGProvider{baseURL: strings.TrimRight(baseURL, "/"), httpClient: httpClient}
}

func (s *SearXNGProvider) Name() string { return searxngProviderName }

func (s *SearXNGProvider) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	count := req.MaxResults
	if count <= 0 {
		count = defaultMaxResults
	}
	if count > searxngMaxResults {
		count = searxngMaxResults
	}

	searchURL := s.baseURL + "/search"
	q := url.Values{}
	q.Set("q", req.Query)
	q.Set("format", "json")
	q.Set("language", "auto")
	q.Set("categories", "general")
	q.Set("pageno", "1")
	q.Set("engines", "") // use instance defaults
	fullURL := searchURL + "?" + q.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return nil, fmt.Errorf("searxng: build request: %w", err)
	}
	httpReq.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("searxng: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return nil, fmt.Errorf("searxng: read body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("searxng: status %d: %s", resp.StatusCode, truncateBody(body))
	}

	var raw searxngResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("searxng: decode response: %w", err)
	}

	limit := count
	if len(raw.Results) < limit {
		limit = len(raw.Results)
	}
	results := make([]SearchResult, 0, limit)
	for _, r := range raw.Results[:limit] {
		results = append(results, SearchResult{
			URL:     r.URL,
			Title:   r.Title,
			Snippet: r.Content,
		})
	}

	return &SearchResponse{Results: results, Query: req.Query}, nil
}

type searxngResponse struct {
	Results []searxngResult `json:"results"`
	Query   string          `json:"query"`
}

type searxngResult struct {
	URL     string  `json:"url"`
	Title   string  `json:"title"`
	Content string  `json:"content"`
	Score   float64 `json:"score,omitempty"`
}



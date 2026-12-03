package providers

import "context"

// The search provider (D159): answers web search queries and optionally
// searches physical places/venues. Core treats returned results as untrusted
// external content.

// SearchQuery is a web search query.
type SearchQuery struct {
	Query          string   `json:"query"`
	Limit          int      `json:"limit,omitempty"`
	RecencyDays    int      `json:"recencyDays,omitempty"`
	IncludeDomains []string `json:"includeDomains,omitempty"`
	ExcludeDomains []string `json:"excludeDomains,omitempty"`
}

// SearchResult is one web search hit.
type SearchResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Snippet     string `json:"snippet"`
	PublishedAt string `json:"publishedAt,omitempty"`
}

// PlacesQuery is a places search query.
type PlacesQuery struct {
	Query        string `json:"query"`
	Location     string `json:"location,omitempty"`
	RadiusMeters int    `json:"radiusMeters,omitempty"`
	Limit        int    `json:"limit,omitempty"`
}

// PlaceResult is one place hit.
type PlaceResult struct {
	Name           string   `json:"name"`
	Address        string   `json:"address,omitempty"`
	URL            string   `json:"url,omitempty"`
	Phone          string   `json:"phone,omitempty"`
	Rating         *float64 `json:"rating,omitempty"`
	DistanceMeters *float64 `json:"distanceMeters,omitempty"`
	Categories     []string `json:"categories,omitempty"`
}

// SearchProvider is a search provider: it answers web search queries.
type SearchProvider interface {
	// Search runs a web search query and returns ranked results.
	Search(ctx context.Context, query SearchQuery) ([]SearchResult, error)
}

// PlacesProvider is the optional places operation of a search provider:
// a provider implements it alongside SearchProvider when its manifest
// lists "places".
type PlacesProvider interface {
	// Places searches for physical places/venues near a location.
	Places(ctx context.Context, query PlacesQuery) ([]PlaceResult, error)
}

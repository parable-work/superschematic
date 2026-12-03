/*
The search provider (D159): what web search and optional places search
tools call. Core passes structured queries and receives untrusted search
results back; providers never receive ambient credentials beyond their
configured slot settings.
*/

/** A web search query. */
export interface SearchQuery {
  readonly query: string;
  readonly limit?: number;
  readonly recencyDays?: number;
  readonly includeDomains?: readonly string[];
  readonly excludeDomains?: readonly string[];
}

/** One web search hit. */
export interface SearchResult {
  readonly title: string;
  readonly url: string;
  readonly snippet: string;
  readonly publishedAt?: string;
}

/** A places search query. */
export interface PlacesQuery {
  readonly query: string;
  readonly location?: string;
  readonly radiusMeters?: number;
  readonly limit?: number;
}

/** One place hit. */
export interface PlaceResult {
  readonly name: string;
  readonly address?: string;
  readonly url?: string;
  readonly phone?: string;
  readonly rating?: number;
  readonly distanceMeters?: number;
  readonly categories?: readonly string[];
}

/** A search provider: answers web search queries and optionally searches places. */
export interface SearchProvider {
  /** Runs a web search query and returns ranked results. */
  search(query: SearchQuery): Promise<readonly SearchResult[]>;
  /** Optional: searches for physical places/venues near a location. */
  places?(query: PlacesQuery): Promise<readonly PlaceResult[]>;
}

//! The search provider (D159): answers web search queries and optionally
//! searches physical places/venues. Core treats returned results as untrusted
//! external content.

use async_trait::async_trait;
use serde::{Deserialize, Serialize};

use crate::BoxError;

/// A web search query.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SearchQuery {
    pub query: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub limit: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub recency_days: Option<u32>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub include_domains: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub exclude_domains: Vec<String>,
}

/// One web search hit.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SearchResult {
    pub title: String,
    pub url: String,
    pub snippet: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub published_at: Option<String>,
}

/// A places search query.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PlacesQuery {
    pub query: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub location: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub radius_meters: Option<u32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub limit: Option<u32>,
}

/// One place hit.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PlaceResult {
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub address: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub url: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub phone: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rating: Option<f64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub distance_meters: Option<f64>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub categories: Vec<String>,
}

/// A search provider. `places` is optional: a provider that implements it
/// says so in its definition's `operations` and its manifest's, and one that
/// does not answers [`Unsupported`](super::Unsupported).
#[async_trait]
pub trait SearchProvider: Send + Sync {
    /// Runs a web search query and returns ranked results.
    async fn search(&self, query: &SearchQuery) -> Result<Vec<SearchResult>, BoxError>;

    /// Searches for physical places/venues near a location.
    async fn places(&self, query: &PlacesQuery) -> Result<Vec<PlaceResult>, BoxError> {
        let _ = query;
        Err(super::unsupported("search provider", "places"))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::providers::Unsupported;

    struct WebOnly;

    #[async_trait]
    impl SearchProvider for WebOnly {
        async fn search(&self, query: &SearchQuery) -> Result<Vec<SearchResult>, BoxError> {
            Ok(vec![SearchResult {
                title: format!("Result for {}", query.query),
                url: "https://example.test".into(),
                snippet: "ok".into(),
                published_at: None,
            }])
        }
    }

    #[tokio::test]
    async fn places_defaults_to_unsupported() {
        let provider = WebOnly;
        let hits = provider
            .search(&SearchQuery {
                query: "Odyssey IMAX".into(),
                ..SearchQuery::default()
            })
            .await
            .unwrap();
        assert_eq!(hits.len(), 1);
        let err = provider
            .places(&PlacesQuery {
                query: "AMC".into(),
                ..PlacesQuery::default()
            })
            .await
            .unwrap_err();
        assert_eq!(
            err.downcast_ref::<Unsupported>(),
            Some(&Unsupported {
                title: "search provider",
                operation: "places",
            })
        );
    }
}

//! A bucket field (D54): how a server, a job or a worker reaches a bucket
//! an API it serves lists, on the provider the environment names (#1088).
//!
//! A connection that names no provider is on GCS, as every connection the
//! gcp and local targets derive is: `<field>_NAME`, and `<field>_ENDPOINT`
//! when an emulator serves the bucket. Those two are the members the Go and
//! TypeScript readers read too, and the vectors of
//! `runtime/http/testdata/stackconfig_parity.json` hold the three to them.
//! The other members are the Rust runtime's alone for now:
//!
//! | Variable | Provider | Value |
//! |----------|----------|-------|
//! | `<field>_PROVIDER` | any | `gcs` (when unset), `s3`, `azure` or `local` |
//! | `<field>_NAME` | gcs, s3, azure (required); local | the bucket's or the container's name |
//! | `<field>_ENDPOINT` | gcs, s3, azure | an http or https URL: an emulator, or an S3-compatible store such as R2 or MinIO |
//! | `<field>_PREFIX` | any | slash-separated segments every object name of the bucket begins with |
//! | `<field>_REGION` | s3 | the bucket's region |
//! | `<field>_PATH_STYLE` | s3 | `true` or `false`: whether the bucket is a path of the endpoint's URL rather than its host |
//! | `<field>_ACCOUNT` | azure (required) | the storage account |
//! | `<field>_ROOT` | local (required) | the absolute path of the directory |
//! | `<field>_URL` | any | `gs://<bucket>[/<prefix>]`, `s3://<bucket>[/<prefix>]`, `az://<container>[/<prefix>]` or `file:///<directory>`, in place of `_PROVIDER`, `_NAME`, `_PREFIX` and `_ROOT` |
//!
//! No member is a credential: each provider's client reaches the bucket
//! as the workload's own identity, from its default credential chain.

use std::collections::HashMap;
use std::fmt;

use super::{process_vars, quote, worker_only, StackConfigError, Vars};

/// Where a bucket's objects are (#1088).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Hash)]
pub enum BucketProvider {
    /// Google Cloud Storage, or an emulator of its API: the `gcs` feature.
    #[default]
    Gcs,
    /// Amazon S3, or a store that speaks its API, such as R2 or MinIO: the
    /// `bucket-s3` feature.
    S3,
    /// Azure Blob Storage: the `bucket-azure` feature.
    Azure,
    /// A directory on the host: the `bucket-local` feature.
    Local,
}

impl BucketProvider {
    /// Every provider, in the order a message lists them.
    pub const ALL: [BucketProvider; 4] = [Self::Gcs, Self::S3, Self::Azure, Self::Local];

    /// The provider's name in `<field>_PROVIDER`.
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Gcs => "gcs",
            Self::S3 => "s3",
            Self::Azure => "azure",
            Self::Local => "local",
        }
    }

    /// The provider `<field>_PROVIDER` names, `None` for no provider's name.
    pub fn parse(name: &str) -> Option<Self> {
        Self::ALL.into_iter().find(|p| p.as_str() == name)
    }

    /// The HTTP runtime's feature that opens a bucket on the provider.
    pub fn feature(self) -> &'static str {
        match self {
            Self::Gcs => "gcs",
            Self::S3 => "bucket-s3",
            Self::Azure => "bucket-azure",
            Self::Local => "bucket-local",
        }
    }

    /// The members a connection on the provider reads beside `PROVIDER`,
    /// `PREFIX` and `URL`, and whether each is required.
    fn members(self) -> &'static [(&'static str, bool)] {
        match self {
            Self::Gcs => &[("NAME", true), ("ENDPOINT", false)],
            Self::S3 => &[
                ("NAME", true),
                ("ENDPOINT", false),
                ("REGION", false),
                ("PATH_STYLE", false),
            ],
            Self::Azure => &[("NAME", true), ("ACCOUNT", true), ("ENDPOINT", false)],
            Self::Local => &[("ROOT", true), ("NAME", false)],
        }
    }
}

impl fmt::Display for BucketProvider {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// A bucket connection: how the server reaches a bucket an API it serves
/// lists in its buckets (D54), on the provider it names (#1088). It holds
/// no credential: on gcp the workload's own account reaches the bucket, on
/// AWS and Azure the identity their default credential chains find, and an
/// emulator checks none.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Bucket {
    /// The bucket's name with its provider: an Azure container's on azure,
    /// and on local the directory's when `<field>_NAME` names none.
    pub name: String,
    /// The base URL of an emulator that serves the provider's API in its
    /// place, such as the local target's fake-gcs-server, or of an
    /// S3-compatible store, without a trailing slash; `None` reaches the
    /// provider itself.
    pub endpoint: Option<String>,
    /// Where the bucket's objects are; GCS when the environment names none.
    pub provider: BucketProvider,
    /// The segments every object name begins with, ending with a slash,
    /// which the bucket adds to each name it is given and strips from each
    /// name it answers; `None` for the whole bucket.
    pub prefix: Option<String>,
    /// On s3, the bucket's region; `None` takes the environment's
    /// (`AWS_REGION`, `AWS_DEFAULT_REGION`), or `us-east-1`.
    pub region: Option<String>,
    /// On s3, whether the bucket is a path of the endpoint's URL (`true`)
    /// or its host (`false`); `None` is a path.
    pub path_style: Option<bool>,
    /// On local, the absolute path of the directory that holds the
    /// objects.
    pub root: Option<String>,
    /// On azure, the storage account.
    pub account: Option<String>,
}

/// Reads the bucket field named `field` from the environment: the members
/// the table of [this module](self) lists, which `<field>_PROVIDER` picks,
/// GCS's when it is unset, and `<field>_ENDPOINT`'s trailing slashes
/// dropped. Refuses a required member that is not set, a member the
/// provider does not read, an endpoint that is no http or https URL with a
/// host, a prefix that is no slash-separated segments, a region, a path
/// style, an account or a root that is no such thing, and a `<field>_URL`
/// beside a member it stands in for.
pub fn load_bucket(field: &str) -> Result<Bucket, StackConfigError> {
    read_bucket(field, &process_vars(field)?)
}

/// [`load_bucket`] over `vars` in place of the environment.
pub fn load_bucket_from(
    field: &str,
    vars: &HashMap<String, String>,
) -> Result<Bucket, StackConfigError> {
    read_bucket(field, vars)
}

/// The members `<field>_URL` stands in for.
const URL_MEMBERS: [&str; 4] = ["PROVIDER", "NAME", "PREFIX", "ROOT"];

/// The members a provider may read, in the order the checks name them.
const MEMBERS: [&str; 6] = [
    "NAME",
    "ENDPOINT",
    "REGION",
    "PATH_STYLE",
    "ACCOUNT",
    "ROOT",
];

fn read_bucket(field: &str, vars: &impl Vars) -> Result<Bucket, StackConfigError> {
    worker_only(
        vars,
        "an R2 binding",
        &[
            format!("{field}_BINDING"),
            format!("{field}_R2_ACCOUNT"),
            format!("{field}_R2_ACCESS_KEY_ID"),
            format!("{field}_R2_TOKEN"),
            format!("{field}_R2_JURISDICTION"),
        ],
    )?;
    let get = |member: &str| vars.get(&format!("{field}_{member}")).to_string();
    let mut values: HashMap<&str, String> = MEMBERS.iter().map(|m| (*m, get(m))).collect();
    let mut provider_name = get("PROVIDER");
    let mut prefix = get("PREFIX");
    let mut problems = Vec::new();

    let url = get("URL");
    let from_url = !url.is_empty();
    if from_url {
        for member in URL_MEMBERS {
            if !get(member).is_empty() {
                problems.push(format!(
                    "environment variable {field}_{member} is set beside {field}_URL, which \
                     stands in for it; set one or the other"
                ));
            }
        }
        match parse_url(&url) {
            Some(parsed) => {
                provider_name = parsed.provider.as_str().to_string();
                prefix = parsed.prefix;
                match parsed.provider {
                    BucketProvider::Local => values.insert("ROOT", parsed.location),
                    _ => values.insert("NAME", parsed.location),
                };
            }
            None => {
                problems.push(format!(
                    "environment variable {field}_URL is {}; want gs://<bucket>[/<prefix>], \
                     s3://<bucket>[/<prefix>], az://<container>[/<prefix>] or \
                     file:///<directory>",
                    quote(&url)
                ));
                return Err(StackConfigError::new(problems));
            }
        }
    }

    let provider = if provider_name.is_empty() {
        BucketProvider::Gcs
    } else if let Some(provider) = BucketProvider::parse(&provider_name) {
        provider
    } else {
        problems.push(format!(
            "environment variable {field}_PROVIDER is {}; want gcs, s3, azure or local",
            quote(&provider_name)
        ));
        return Err(StackConfigError::new(problems));
    };

    let reads = provider.members();
    for member in MEMBERS {
        let value = &values[member];
        match reads.iter().find(|(name, _)| *name == member) {
            Some((_, true)) if value.is_empty() => problems.push(if member == "NAME" {
                // The message Go's and TypeScript's readers give.
                format!("required environment variable {field}_NAME is not set")
            } else {
                format!(
                    "required environment variable {field}_{member} is not set: a bucket on \
                     {provider} reads it"
                )
            }),
            None if !value.is_empty() => problems.push(format!(
                "environment variable {field}_{member} is set, which a bucket on {provider} \
                 does not read"
            )),
            _ => {}
        }
    }
    let endpoint = &values["ENDPOINT"];
    if !endpoint.is_empty() && !is_endpoint(endpoint) {
        problems.push(format!(
            "environment variable {field}_ENDPOINT is {}; want an http or https URL",
            quote(endpoint)
        ));
    }
    let region = &values["REGION"];
    if !region.is_empty() && !is_region(region) {
        problems.push(format!(
            "environment variable {field}_REGION is {}; want a region's name, such as \
             us-east-1 or auto",
            quote(region)
        ));
    }
    let path_style = match values["PATH_STYLE"].as_str() {
        "" => None,
        "true" => Some(true),
        "false" => Some(false),
        other => {
            problems.push(format!(
                "environment variable {field}_PATH_STYLE is {}; want true or false",
                quote(other)
            ));
            None
        }
    };
    let account = &values["ACCOUNT"];
    if !account.is_empty() && !is_account(account) {
        problems.push(format!(
            "environment variable {field}_ACCOUNT is {}; want a storage account's name: 3 to \
             24 lowercase letters and digits",
            quote(account)
        ));
    }
    let root = &values["ROOT"];
    if !root.is_empty() && !std::path::Path::new(root).is_absolute() {
        problems.push(format!(
            "environment variable {field}_ROOT is {}; want an absolute path",
            quote(root)
        ));
    }
    let prefix = match normalize_prefix(&prefix) {
        Ok(prefix) => prefix,
        Err(()) => {
            let source = if from_url { "URL's prefix" } else { "PREFIX" };
            problems.push(format!(
                "environment variable {field}_{source} is {}; want slash-separated segments, \
                 with no empty, . or .. segment, no leading slash, and no backslash or control \
                 character",
                quote(&prefix)
            ));
            None
        }
    };
    if !problems.is_empty() {
        return Err(StackConfigError::new(problems));
    }
    let set = |member: &str| (!values[member].is_empty()).then(|| values[member].clone());
    let root = set("ROOT");
    let name = match (set("NAME"), &root) {
        (Some(name), _) => name,
        (None, Some(root)) => root.clone(),
        (None, None) => String::new(),
    };
    Ok(Bucket {
        name,
        endpoint: set("ENDPOINT").map(|e| e.trim_end_matches('/').to_string()),
        provider,
        prefix,
        region: set("REGION"),
        path_style,
        root,
        account: set("ACCOUNT"),
    })
}

/// What a `<field>_URL` names.
struct ParsedUrl {
    provider: BucketProvider,
    /// The bucket's or the container's name, or on local the directory.
    location: String,
    prefix: String,
}

/// Reads `gs://<bucket>[/<prefix>]`, `s3://<bucket>[/<prefix>]`,
/// `az://<container>[/<prefix>]` and `file:///<directory>`.
fn parse_url(url: &str) -> Option<ParsedUrl> {
    if let Some(path) = url.strip_prefix("file://") {
        // file:///<directory>: no host, and an absolute path.
        if !path.starts_with('/') || path.chars().any(char::is_control) {
            return None;
        }
        return Some(ParsedUrl {
            provider: BucketProvider::Local,
            location: path.to_string(),
            prefix: String::new(),
        });
    }
    let (provider, rest) = [
        ("gs://", BucketProvider::Gcs),
        ("s3://", BucketProvider::S3),
        ("az://", BucketProvider::Azure),
    ]
    .into_iter()
    .find_map(|(scheme, provider)| url.strip_prefix(scheme).map(|rest| (provider, rest)))?;
    let (name, prefix) = rest.split_once('/').unwrap_or((rest, ""));
    if name.is_empty() || name.contains(['?', '#', '@', ':']) || name.chars().any(char::is_control)
    {
        return None;
    }
    Some(ParsedUrl {
        provider,
        location: name.to_string(),
        prefix: prefix.to_string(),
    })
}

/// A prefix as a connection holds it: `None` for none, and otherwise its
/// segments with a slash after the last. `Err` for a prefix that is no
/// slash-separated segments: one with a leading slash, an empty, `.` or
/// `..` segment, a backslash or a control character.
fn normalize_prefix(prefix: &str) -> Result<Option<String>, ()> {
    if prefix.is_empty() {
        return Ok(None);
    }
    let trimmed = prefix.strip_suffix('/').unwrap_or(prefix);
    let valid = !trimmed.is_empty()
        && !prefix.contains('\\')
        && !prefix.chars().any(char::is_control)
        && trimmed
            .split('/')
            .all(|segment| !matches!(segment, "" | "." | ".."));
    if !valid {
        return Err(());
    }
    Ok(Some(format!("{trimmed}/")))
}

/// Whether `endpoint` begins as Go's `^https?://[^/?#]+` does: an http or
/// https URL with a host.
pub(crate) fn is_endpoint(endpoint: &str) -> bool {
    let rest = endpoint
        .strip_prefix("http://")
        .or_else(|| endpoint.strip_prefix("https://"));
    rest.and_then(|rest| rest.chars().next())
        .is_some_and(|first| !matches!(first, '/' | '?' | '#'))
}

/// Whether `region` is a region's name: letters, digits and hyphens, such
/// as `us-east-1`, or R2's `auto`.
fn is_region(region: &str) -> bool {
    region.len() <= 64
        && region
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-')
}

/// Whether `account` is an Azure storage account's name: 3 to 24
/// lowercase letters and digits.
fn is_account(account: &str) -> bool {
    (3..=24).contains(&account.len())
        && account
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn vars(pairs: &[(&str, &str)]) -> HashMap<String, String> {
        pairs
            .iter()
            .map(|(name, value)| (name.to_string(), value.to_string()))
            .collect()
    }

    fn load(pairs: &[(&str, &str)]) -> Result<Bucket, Vec<String>> {
        load_bucket_from("B", &vars(pairs)).map_err(|err| err.problems().to_vec())
    }

    #[test]
    fn a_connection_that_names_no_provider_is_on_gcs() {
        assert_eq!(
            load(&[
                ("B_NAME", "shop-media"),
                ("B_ENDPOINT", "http://127.0.0.1:4443/")
            ]),
            Ok(Bucket {
                name: "shop-media".to_string(),
                endpoint: Some("http://127.0.0.1:4443".to_string()),
                ..Bucket::default()
            })
        );
        assert_eq!(
            load(&[
                ("B_PROVIDER", "gcs"),
                ("B_NAME", "m"),
                ("B_PREFIX", "shop/media")
            ]),
            Ok(Bucket {
                name: "m".to_string(),
                prefix: Some("shop/media/".to_string()),
                ..Bucket::default()
            })
        );
        assert_eq!(
            load(&[]),
            Err(vec![
                "required environment variable B_NAME is not set".to_string()
            ])
        );
    }

    #[test]
    fn an_s3_connection_reads_its_region_and_path_style() {
        assert_eq!(
            load(&[
                ("B_PROVIDER", "s3"),
                ("B_NAME", "media"),
                ("B_ENDPOINT", "http://127.0.0.1:9000"),
                ("B_REGION", "auto"),
                ("B_PATH_STYLE", "true"),
                ("B_PREFIX", "tenant-a/"),
            ]),
            Ok(Bucket {
                name: "media".to_string(),
                endpoint: Some("http://127.0.0.1:9000".to_string()),
                provider: BucketProvider::S3,
                prefix: Some("tenant-a/".to_string()),
                region: Some("auto".to_string()),
                path_style: Some(true),
                ..Bucket::default()
            })
        );
        assert_eq!(
            load(&[
                ("B_PROVIDER", "s3"),
                ("B_REGION", "us east"),
                ("B_PATH_STYLE", "yes"),
                ("B_ACCOUNT", "acct"),
            ]),
            Err(vec![
                "required environment variable B_NAME is not set".to_string(),
                "environment variable B_ACCOUNT is set, which a bucket on s3 does not read"
                    .to_string(),
                "environment variable B_REGION is \"us east\"; want a region's name, such as us-east-1 or auto".to_string(),
                "environment variable B_PATH_STYLE is \"yes\"; want true or false".to_string(),
            ])
        );
    }

    #[test]
    fn an_azure_connection_names_its_account() {
        assert_eq!(
            load(&[
                ("B_PROVIDER", "azure"),
                ("B_NAME", "media"),
                ("B_ACCOUNT", "shopstore"),
            ]),
            Ok(Bucket {
                name: "media".to_string(),
                provider: BucketProvider::Azure,
                account: Some("shopstore".to_string()),
                ..Bucket::default()
            })
        );
        assert_eq!(
            load(&[
                ("B_PROVIDER", "azure"),
                ("B_NAME", "media"),
                ("B_REGION", "x")
            ]),
            Err(vec![
                "environment variable B_REGION is set, which a bucket on azure does not read"
                    .to_string(),
                "required environment variable B_ACCOUNT is not set: a bucket on azure reads it"
                    .to_string(),
            ])
        );
        assert_eq!(
            load(&[("B_PROVIDER", "azure"), ("B_NAME", "m"), ("B_ACCOUNT", "Shop_Store")]),
            Err(vec!["environment variable B_ACCOUNT is \"Shop_Store\"; want a storage account's name: 3 to 24 lowercase letters and digits".to_string()])
        );
    }

    #[test]
    fn a_local_connection_reads_an_absolute_root() {
        assert_eq!(
            load(&[("B_PROVIDER", "local"), ("B_ROOT", "/var/lib/shop/media")]),
            Ok(Bucket {
                name: "/var/lib/shop/media".to_string(),
                provider: BucketProvider::Local,
                root: Some("/var/lib/shop/media".to_string()),
                ..Bucket::default()
            })
        );
        assert_eq!(
            load(&[
                ("B_PROVIDER", "local"),
                ("B_ROOT", "/d"),
                ("B_NAME", "media")
            ])
            .map(|b| b.name),
            Ok("media".to_string())
        );
        assert_eq!(
            load(&[
                ("B_PROVIDER", "local"),
                ("B_ROOT", "media"),
                ("B_ENDPOINT", "http://x"),
            ]),
            Err(vec![
                "environment variable B_ENDPOINT is set, which a bucket on local does not read"
                    .to_string(),
                "environment variable B_ROOT is \"media\"; want an absolute path".to_string(),
            ])
        );
        assert_eq!(
            load(&[("B_PROVIDER", "local")]),
            Err(vec![
                "required environment variable B_ROOT is not set: a bucket on local reads it"
                    .to_string()
            ])
        );
    }

    #[test]
    fn an_unknown_provider_and_a_bad_prefix_are_refused() {
        assert_eq!(
            load(&[("B_PROVIDER", "S3"), ("B_NAME", "m")]),
            Err(vec![
                "environment variable B_PROVIDER is \"S3\"; want gcs, s3, azure or local"
                    .to_string()
            ])
        );
        for bad in ["/a", "a//b", "a/../b", ".", "a\\b", "a\nb", "/"] {
            let got = load(&[("B_NAME", "m"), ("B_PREFIX", bad)]).unwrap_err();
            assert_eq!(got.len(), 1, "{bad:?}: {got:?}");
            assert!(
                got[0].starts_with("environment variable B_PREFIX is"),
                "{bad:?}: {got:?}"
            );
        }
        for (ok, want) in [("a", "a/"), ("a/b/", "a/b/"), ("é/x", "é/x/")] {
            assert_eq!(
                load(&[("B_NAME", "m"), ("B_PREFIX", ok)])
                    .unwrap()
                    .prefix
                    .as_deref(),
                Some(want)
            );
        }
    }

    #[test]
    fn a_url_stands_in_for_the_provider_name_prefix_and_root() {
        for (url, provider, name, prefix) in [
            ("gs://media", BucketProvider::Gcs, "media", None),
            (
                "s3://media/tenant-a",
                BucketProvider::S3,
                "media",
                Some("tenant-a/"),
            ),
            (
                "az://media/a/b/",
                BucketProvider::Azure,
                "media",
                Some("a/b/"),
            ),
            (
                "file:///srv/media",
                BucketProvider::Local,
                "/srv/media",
                None,
            ),
        ] {
            let mut pairs = vec![("B_URL", url)];
            if provider == BucketProvider::Azure {
                pairs.push(("B_ACCOUNT", "shopstore"));
            }
            let bucket = load(&pairs).unwrap();
            assert_eq!(bucket.provider, provider, "{url}");
            assert_eq!(bucket.name, name, "{url}");
            assert_eq!(bucket.prefix.as_deref(), prefix, "{url}");
        }
        assert_eq!(
            load(&[("B_URL", "file:///srv/media")])
                .unwrap()
                .root
                .as_deref(),
            Some("/srv/media")
        );
        assert_eq!(
            load(&[("B_URL", "s3://media"), ("B_NAME", "other"), ("B_PROVIDER", "s3")]),
            Err(vec![
                "environment variable B_PROVIDER is set beside B_URL, which stands in for it; set one or the other".to_string(),
                "environment variable B_NAME is set beside B_URL, which stands in for it; set one or the other".to_string(),
            ])
        );
        for bad in ["ftp://m", "s3://", "s3:///p", "file://host/p", "gs://a:b"] {
            let got = load(&[("B_URL", bad)]).unwrap_err();
            assert!(
                got[0].starts_with("environment variable B_URL is"),
                "{bad}: {got:?}"
            );
        }
        assert!(load(&[("B_URL", "s3://m/a//b")]).unwrap_err()[0]
            .starts_with("environment variable B_URL's prefix is"));
    }

    #[test]
    fn an_r2_binding_is_still_a_workers_alone() {
        assert_eq!(
            load(&[("B_NAME", "m"), ("B_BINDING", "MEDIA")]),
            Err(vec![
                "environment variable B_BINDING is set: only a Worker reads an R2 binding (D64)"
                    .to_string()
            ])
        );
    }

    #[test]
    fn an_endpoint_is_an_http_or_https_url_with_a_host() {
        for ok in ["http://a", "https://a:1/b", "http://127.0.0.1:24443"] {
            assert!(is_endpoint(ok), "{ok}");
        }
        for bad in [
            "a",
            "http://",
            "https:///a",
            "ftp://a",
            "http://?a",
            "HTTP://a",
        ] {
            assert!(!is_endpoint(bad), "{bad}");
        }
    }
}

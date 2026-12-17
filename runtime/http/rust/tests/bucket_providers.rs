//! The Bucket contract (D54, D142) on the providers beside GCS (#1088),
//! each opened by `bucket::open` from the variables its bucket field
//! reads: a local directory, always, bare and under a prefix; and, when
//! the environment names them, an S3-compatible store and an Azure Blob
//! Storage emulator, such as these containers:
//!
//! ```sh
//! docker run --rm -d -p 7070:7070 -e ROOT_ACCESS_KEY=testkey \
//!   -e ROOT_SECRET_KEY=testsecret versity/versitygw posix /tmp
//! docker run --rm -d -p 10000:10000 mcr.microsoft.com/azure-storage/azurite \
//!   azurite-blob --blobHost 0.0.0.0
//! SUPERSCHEMATIC_TEST_S3_ENDPOINT=http://127.0.0.1:7070 \
//! AWS_ACCESS_KEY_ID=testkey AWS_SECRET_ACCESS_KEY=testsecret \
//! SUPERSCHEMATIC_TEST_AZURE_ENDPOINT=http://127.0.0.1:10000/devstoreaccount1 \
//! AZURE_STORAGE_ACCOUNT_KEY=<Azurite's well-known key> \
//! cargo test --features bucket-all --test bucket_providers
//! ```
//!
//! The S3 run makes its bucket, SUPERSCHEMATIC_TEST_S3_BUCKET or
//! test-bucket, when it is missing (with curl's --aws-sigv4), and puts its
//! objects under a prefix of its own; the Azure run makes a container of
//! its own.

use std::collections::HashMap;
use std::pin::Pin;
use std::sync::Arc;
use std::task::{Context, Poll};
use std::time::Duration;

use superschematic_http_runtime::bucket::{
    self, Body, Bucket, BucketError, ContentBucket, ContentPutOptions, ListOptions, PutOptions,
    SignedUrlOptions, Stream,
};
use superschematic_http_runtime::stackconfig::{self, BucketProvider};

/// Opens the bucket the variables of field `B` name.
fn open(pairs: &[(&str, &str)]) -> Arc<dyn Bucket> {
    let vars: HashMap<String, String> = pairs
        .iter()
        .map(|(name, value)| (format!("B_{name}"), value.to_string()))
        .collect();
    let connection = stackconfig::load_bucket_from("B", &vars).expect("the connection loads");
    bucket::open(&connection).expect("the bucket opens")
}

/// A stream of two chunks.
struct Two(Vec<&'static str>);

impl Stream for Two {
    type Item = Result<Vec<u8>, std::io::Error>;

    fn poll_next(mut self: Pin<&mut Self>, _cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        Poll::Ready((!self.0.is_empty()).then(|| Ok(self.0.remove(0).as_bytes().to_vec())))
    }
}

fn names(page: &bucket::Page) -> Vec<&str> {
    page.objects.iter().map(|o| o.name.as_str()).collect()
}

/// What every provider does alike: put, head, get, a put only when absent
/// and a race of them, list in name order a page at a time, delete, a
/// content bucket over it, and names no provider stores refused.
async fn contract(bucket: Arc<dyn Bucket>) {
    writes_and_reads(&bucket).await;
    puts_only_when_absent(&bucket).await;
    lists_in_name_order(&bucket).await;
    deletes(&bucket).await;
    names_by_content(&bucket).await;
    refuses_names_no_provider_stores(&bucket).await;
    for name in ["products/a.png", "products/ab.png", "race/x"] {
        bucket.delete(name).await.unwrap();
    }
}

async fn writes_and_reads(bucket: &Arc<dyn Bucket>) {
    let put = bucket
        .put(
            "products/a.png",
            Body::from("png bytes"),
            PutOptions::content_type("image/png"),
        )
        .await
        .unwrap();
    assert!(put.created);
    assert_eq!(put.object.name, "products/a.png");
    assert_eq!(put.object.size, 9);
    assert_eq!(put.object.content_type.as_deref(), Some("image/png"));

    let head = bucket.head("products/a.png").await.unwrap().unwrap();
    assert_eq!(head.name, "products/a.png");
    assert_eq!(head.size, 9);
    assert_eq!(head.content_type.as_deref(), Some("image/png"));
    assert!(head.updated.is_some());
    assert_eq!(bucket.head("products/none.png").await.unwrap(), None);

    let reader = bucket.get("products/a.png").await.unwrap();
    assert_eq!(reader.object.content_type.as_deref(), Some("image/png"));
    assert_eq!(reader.bytes().await.unwrap(), b"png bytes");

    let streamed = bucket
        .put(
            "products/b.txt",
            Body::from_stream(Two(vec!["streamed ", "bytes"])),
            PutOptions::content_type("text/plain"),
        )
        .await
        .unwrap();
    assert_eq!(streamed.object.size, 14);
    let reader = bucket.get("products/b.txt").await.unwrap();
    assert_eq!(reader.bytes().await.unwrap(), b"streamed bytes");
}

async fn puts_only_when_absent(bucket: &Arc<dyn Bucket>) {
    // A put only when absent leaves the object there (D142).
    let again = bucket
        .put(
            "products/a.png",
            Body::from("other"),
            PutOptions::content_type("image/png").if_absent(),
        )
        .await
        .unwrap();
    assert!(!again.created);
    assert_eq!(again.object.size, 9);
    assert_eq!(
        bucket
            .get("products/a.png")
            .await
            .unwrap()
            .bytes()
            .await
            .unwrap(),
        b"png bytes"
    );

    // Of puts of one name at once, one writes it.
    let racers: Vec<_> = (0..8)
        .map(|i| {
            let bucket = Arc::clone(bucket);
            tokio::spawn(async move {
                bucket
                    .put(
                        "race/x",
                        Body::from(format!("racer {i}")),
                        PutOptions::default().if_absent(),
                    )
                    .await
                    .unwrap()
            })
        })
        .collect();
    let mut created = 0;
    for racer in racers {
        if racer.await.unwrap().created {
            created += 1;
        }
    }
    assert_eq!(created, 1);
    let won = bucket.get("race/x").await.unwrap().bytes().await.unwrap();
    assert!(won.starts_with(b"racer "), "{won:?}");
}

async fn lists_in_name_order(bucket: &Arc<dyn Bucket>) {
    // A list reads names in order, a page at a time.
    bucket
        .put("products/ab.png", Body::from("ab"), PutOptions::default())
        .await
        .unwrap();
    let first = bucket
        .list(ListOptions {
            page_size: Some(2),
            ..ListOptions::prefix("products/")
        })
        .await
        .unwrap();
    assert_eq!(names(&first), ["products/a.png", "products/ab.png"]);
    let second = bucket
        .list(ListOptions {
            page_size: Some(2),
            page_token: first.next_page_token.clone(),
            ..ListOptions::prefix("products/")
        })
        .await
        .unwrap();
    assert_eq!(names(&second), ["products/b.txt"]);
    assert_eq!(second.next_page_token, None);
    assert_eq!(second.objects[0].size, 14);
    let partial = bucket
        .list(ListOptions::prefix("products/a"))
        .await
        .unwrap();
    assert_eq!(names(&partial), ["products/a.png", "products/ab.png"]);
    let all = bucket.list(ListOptions::default()).await.unwrap();
    assert_eq!(
        names(&all),
        [
            "products/a.png",
            "products/ab.png",
            "products/b.txt",
            "race/x"
        ]
    );
    assert!(bucket
        .list(ListOptions::prefix("none/"))
        .await
        .unwrap()
        .objects
        .is_empty());
}

async fn deletes(bucket: &Arc<dyn Bucket>) {
    // A delete removes the object, and a second finds none.
    bucket.delete("products/b.txt").await.unwrap();
    assert!(bucket
        .delete("products/b.txt")
        .await
        .unwrap_err()
        .is_not_found());
    assert!(bucket
        .get("products/b.txt")
        .await
        .unwrap_err()
        .is_not_found());
    assert_eq!(bucket.head("products/b.txt").await.unwrap(), None);
}

async fn names_by_content(bucket: &Arc<dyn Bucket>) {
    // A content bucket over it names each object by its bytes.
    let content = ContentBucket::new(Arc::clone(bucket), 0);
    let one = content
        .put(
            Body::from("same bytes"),
            ContentPutOptions::content_type("text/plain"),
        )
        .await
        .unwrap();
    assert!(one.created);
    let two = content
        .put(Body::from("same bytes"), ContentPutOptions::default())
        .await
        .unwrap();
    assert!(!two.created);
    assert_eq!(one.hash, two.hash);
    assert!(content.has(&one.hash).await.unwrap());
    let missing = "0".repeat(64);
    assert_eq!(
        content
            .missing(&[one.hash.as_str(), &missing])
            .await
            .unwrap(),
        [missing]
    );
    bucket
        .delete(&bucket::content_name(&one.hash).unwrap())
        .await
        .unwrap();
}

async fn refuses_names_no_provider_stores(bucket: &Arc<dyn Bucket>) {
    for bad in ["a//b", "../a", "a/"] {
        let err = bucket
            .put(bad, Body::from("x"), PutOptions::default())
            .await
            .unwrap_err();
        assert!(
            matches!(err, BucketError::Invalid(_) | BucketError::InvalidName(_)),
            "{bad}: {err}"
        );
    }
}

fn temp_root() -> std::path::PathBuf {
    std::env::temp_dir().join(format!(
        "bucket-providers-{}",
        uuid::Uuid::new_v4().simple()
    ))
}

#[tokio::test(flavor = "multi_thread")]
async fn a_bucket_on_a_local_directory() {
    let root = temp_root();
    let bucket = open(&[("PROVIDER", "local"), ("ROOT", root.to_str().unwrap())]);
    contract(Arc::clone(&bucket)).await;

    // The objects are files under the root, and a delete leaves no
    // directory behind.
    bucket
        .put("a/b/c.txt", Body::from("c"), PutOptions::default())
        .await
        .unwrap();
    assert_eq!(std::fs::read(root.join("a/b/c.txt")).unwrap(), b"c");
    bucket.delete("a/b/c.txt").await.unwrap();
    assert!(!root.join("a").exists());

    // It signs no URL.
    let err = bucket
        .signed_url("a.png", SignedUrlOptions::get(Duration::from_secs(60)))
        .await
        .unwrap_err();
    assert!(err.to_string().contains("signs no URL"), "{err}");
    std::fs::remove_dir_all(&root).unwrap();
}

#[tokio::test(flavor = "multi_thread")]
async fn a_bucket_under_a_prefix_on_a_local_directory() {
    let root = temp_root();
    let url = format!("file://{}", root.display());
    let raw = open(&[("PROVIDER", "local"), ("ROOT", root.to_str().unwrap())]);
    raw.put("outside.txt", Body::from("o"), PutOptions::default())
        .await
        .unwrap();
    let scoped = open(&[
        ("PROVIDER", "local"),
        ("ROOT", root.to_str().unwrap()),
        ("PREFIX", "tenant-a"),
    ]);
    contract(Arc::clone(&scoped)).await;
    scoped
        .put("x.txt", Body::from("x"), PutOptions::default())
        .await
        .unwrap();
    assert!(root.join("tenant-a/x.txt").is_file());
    assert_eq!(
        names(&scoped.list(ListOptions::default()).await.unwrap()),
        ["x.txt"]
    );
    // The URL shorthand opens the same directory.
    let same = open(&[("URL", &url)]);
    assert_eq!(
        names(&same.list(ListOptions::default()).await.unwrap()),
        ["outside.txt", "tenant-a/x.txt"]
    );
    std::fs::remove_dir_all(&root).unwrap();
}

#[test]
fn a_provider_the_build_leaves_out_is_refused_by_name() {
    let connection = stackconfig::Bucket {
        name: "media".to_string(),
        provider: BucketProvider::Azure,
        account: Some("shopstore".to_string()),
        ..stackconfig::Bucket::default()
    };
    let opened = bucket::open(&connection);
    assert_eq!(opened.is_ok(), cfg!(feature = "bucket-azure"));
    if let Err(err) = opened {
        assert!(err.to_string().contains("bucket-azure feature"), "{err}");
    }
}

/// The S3-compatible store SUPERSCHEMATIC_TEST_S3_ENDPOINT names, such as
/// MinIO, with the keys in AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.
#[cfg(feature = "bucket-s3")]
#[tokio::test(flavor = "multi_thread")]
async fn a_bucket_on_an_s3_compatible_store() {
    let Some(endpoint) = std::env::var("SUPERSCHEMATIC_TEST_S3_ENDPOINT")
        .ok()
        .filter(|e| !e.is_empty())
    else {
        eprintln!("SUPERSCHEMATIC_TEST_S3_ENDPOINT is unset: skipping the S3 run");
        return;
    };
    let name = std::env::var("SUPERSCHEMATIC_TEST_S3_BUCKET")
        .ok()
        .filter(|n| !n.is_empty())
        .unwrap_or_else(|| "test-bucket".to_string());
    make_s3_bucket(&endpoint, &name).await;
    let run = format!("run-{}", uuid::Uuid::new_v4().simple());
    let bucket = open(&[
        ("PROVIDER", "s3"),
        ("NAME", &name),
        ("ENDPOINT", &endpoint),
        ("REGION", "us-east-1"),
        ("PATH_STYLE", "true"),
        ("PREFIX", &run),
    ]);
    contract(Arc::clone(&bucket)).await;

    // A signed URL lets whoever holds it get the object, and put one with
    // the content type it names, and no other.
    bucket
        .put(
            "signed/a.txt",
            Body::from("signed"),
            PutOptions::content_type("text/plain"),
        )
        .await
        .unwrap();
    let http = reqwest::Client::new();
    let get = bucket
        .signed_url(
            "signed/a.txt",
            SignedUrlOptions::get(Duration::from_secs(60)),
        )
        .await
        .unwrap();
    let got = http.get(&get).send().await.unwrap();
    assert!(got.status().is_success(), "{}", got.status());
    assert_eq!(got.text().await.unwrap(), "signed");
    let put = bucket
        .signed_url(
            "signed/b.png",
            SignedUrlOptions::put(Duration::from_secs(60)).with_content_type("image/png"),
        )
        .await
        .unwrap();
    let wrong = http
        .put(&put)
        .header("content-type", "text/html")
        .body("<p>")
        .send()
        .await
        .unwrap();
    assert!(!wrong.status().is_success(), "{}", wrong.status());
    let right = http
        .put(&put)
        .header("content-type", "image/png")
        .body("png")
        .send()
        .await
        .unwrap();
    assert!(right.status().is_success(), "{}", right.status());
    let head = bucket.head("signed/b.png").await.unwrap().unwrap();
    assert_eq!(head.content_type.as_deref(), Some("image/png"));
    for name in ["signed/a.txt", "signed/b.png"] {
        bucket.delete(name).await.unwrap();
    }
}

/// Makes the bucket `name` on the store at `endpoint` when a list finds it
/// missing: S3's CreateBucket, a PUT of the bucket's path, which curl signs
/// with the environment's keys.
#[cfg(feature = "bucket-s3")]
async fn make_s3_bucket(endpoint: &str, name: &str) {
    let connection = stackconfig::Bucket {
        name: name.to_string(),
        provider: BucketProvider::S3,
        endpoint: Some(endpoint.to_string()),
        region: Some("us-east-1".to_string()),
        path_style: Some(true),
        ..stackconfig::Bucket::default()
    };
    let probe = bucket::open(&connection).unwrap();
    match probe.list(ListOptions::default()).await {
        Ok(_) => {}
        Err(err) => {
            let url = format!("{endpoint}/{name}");
            let status = std::process::Command::new("curl")
                .args([
                    "-sf",
                    "-X",
                    "PUT",
                    "--aws-sigv4",
                    "aws:amz:us-east-1:s3",
                    "--user",
                ])
                .arg(format!(
                    "{}:{}",
                    std::env::var("AWS_ACCESS_KEY_ID").unwrap_or_default(),
                    std::env::var("AWS_SECRET_ACCESS_KEY").unwrap_or_default()
                ))
                .arg(&url)
                .status()
                .expect("curl runs");
            assert!(status.success(), "make bucket {name} after {err}");
        }
    }
}

/// Azurite's well-known account and key.
#[cfg(feature = "bucket-azure")]
const AZURITE_ACCOUNT: &str = "devstoreaccount1";

/// The Azure Blob Storage endpoint SUPERSCHEMATIC_TEST_AZURE_ENDPOINT
/// names, such as an Azurite container's account URL
/// (`http://127.0.0.1:10000/devstoreaccount1`), with the account key in
/// AZURE_STORAGE_ACCOUNT_KEY:
///
/// ```sh
/// docker run --rm -d -p 10000:10000 mcr.microsoft.com/azure-storage/azurite \
///   azurite-blob --blobHost 0.0.0.0
/// SUPERSCHEMATIC_TEST_AZURE_ENDPOINT=http://127.0.0.1:10000/devstoreaccount1 \
/// AZURE_STORAGE_ACCOUNT_KEY=<Azurite's well-known key> \
/// cargo test --features bucket-all --test bucket_providers
/// ```
#[cfg(feature = "bucket-azure")]
#[tokio::test(flavor = "multi_thread")]
async fn a_container_on_azure_blob_storage() {
    let Some(endpoint) = std::env::var("SUPERSCHEMATIC_TEST_AZURE_ENDPOINT")
        .ok()
        .filter(|e| !e.is_empty())
    else {
        eprintln!("SUPERSCHEMATIC_TEST_AZURE_ENDPOINT is unset: skipping the Azure run");
        return;
    };
    let key = std::env::var("AZURE_STORAGE_ACCOUNT_KEY").expect("AZURE_STORAGE_ACCOUNT_KEY is set");
    let container = format!("run{}", uuid::Uuid::new_v4().simple());
    make_azure_container(&endpoint, &key, &container).await;
    let bucket = open(&[
        ("PROVIDER", "azure"),
        ("NAME", &container),
        ("ACCOUNT", AZURITE_ACCOUNT),
        ("ENDPOINT", &endpoint),
        ("PREFIX", "media"),
    ]);
    contract(Arc::clone(&bucket)).await;

    // A signed GET URL reads the object; a PUT URL that names a content
    // type is refused, since a SAS signs no header, and one that names
    // none writes the object.
    bucket
        .put(
            "signed/a.txt",
            Body::from("signed"),
            PutOptions::content_type("text/plain"),
        )
        .await
        .unwrap();
    let http = reqwest::Client::new();
    let get = bucket
        .signed_url(
            "signed/a.txt",
            SignedUrlOptions::get(Duration::from_secs(60)),
        )
        .await
        .unwrap();
    let got = http.get(&get).send().await.unwrap();
    assert!(got.status().is_success(), "{}", got.status());
    assert_eq!(got.text().await.unwrap(), "signed");
    let refused = bucket
        .signed_url(
            "signed/b.png",
            SignedUrlOptions::put(Duration::from_secs(60)).with_content_type("image/png"),
        )
        .await
        .unwrap_err();
    assert!(
        refused.to_string().contains("binds no Content-Type"),
        "{refused}"
    );
    let put = bucket
        .signed_url(
            "signed/b.png",
            SignedUrlOptions::put(Duration::from_secs(60)),
        )
        .await
        .unwrap();
    let wrote = http
        .put(&put)
        .header("x-ms-blob-type", "BlockBlob")
        .header("content-type", "image/png")
        .body("png")
        .send()
        .await
        .unwrap();
    assert!(wrote.status().is_success(), "{}", wrote.status());
    assert_eq!(bucket.head("signed/b.png").await.unwrap().unwrap().size, 3);
    for name in ["signed/a.txt", "signed/b.png"] {
        bucket.delete(name).await.unwrap();
    }
}

/// Makes the container `name` at the account `endpoint` names, with a
/// request signed with the account's shared key.
#[cfg(feature = "bucket-azure")]
async fn make_azure_container(endpoint: &str, key: &str, name: &str) {
    use base64::Engine as _;
    let date = httpdate(std::time::SystemTime::now());
    let version = "2021-08-06";
    let to_sign = format!(
        "PUT\n\n\n\n\n\n\n\n\n\n\n\nx-ms-date:{date}\nx-ms-version:{version}\n/{AZURITE_ACCOUNT}/{AZURITE_ACCOUNT}/{name}\nrestype:container"
    );
    let secret = base64::engine::general_purpose::STANDARD
        .decode(key)
        .unwrap();
    let signature = aws_lc_rs::hmac::sign(
        &aws_lc_rs::hmac::Key::new(aws_lc_rs::hmac::HMAC_SHA256, &secret),
        to_sign.as_bytes(),
    );
    let authorization = format!(
        "SharedKey {AZURITE_ACCOUNT}:{}",
        base64::engine::general_purpose::STANDARD.encode(signature.as_ref())
    );
    let response = reqwest::Client::new()
        .put(format!("{endpoint}/{name}?restype=container"))
        .header("x-ms-date", date)
        .header("x-ms-version", version)
        .header("authorization", authorization)
        .header("content-length", "0")
        .send()
        .await
        .unwrap();
    let status = response.status();
    assert!(
        status.is_success(),
        "make container {name}: {status}: {}",
        response.text().await.unwrap_or_default()
    );
}

/// `time` as an HTTP date, `Sun, 06 Nov 1994 08:49:37 GMT`.
#[cfg(feature = "bucket-azure")]
fn httpdate(time: std::time::SystemTime) -> String {
    let secs = time
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs();
    let days = (secs / 86_400) as i64;
    let (h, m, s) = (secs % 86_400 / 3600, secs % 3600 / 60, secs % 60);
    // Civil from days (Howard Hinnant's algorithm).
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let day = doy - (153 * mp + 2) / 5 + 1;
    let month = if mp < 10 { mp + 3 } else { mp - 9 };
    let year = yoe + era * 400 + i64::from(month <= 2);
    let weekday = ["Thu", "Fri", "Sat", "Sun", "Mon", "Tue", "Wed"][days.rem_euclid(7) as usize];
    let month = [
        "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
    ][(month - 1) as usize];
    format!("{weekday}, {day:02} {month} {year} {h:02}:{m:02}:{s:02} GMT")
}

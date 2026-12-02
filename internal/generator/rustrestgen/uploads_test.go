package rustrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

const filesService = "fixture-files-api"

// TestGenerateFileUploadsAndDownloads verifies that rustrestgen generates
// multipart upload extraction and FileDownload responses for fixture-files-api,
// while still routing @manualRouteRegistration file operations to ManualEndpoints.
func TestGenerateFileUploadsAndDownloads(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, filesService))
	if err != nil {
		t.Fatalf("load %s: %v", filesService, err)
	}
	output, err := generateFrom(schema, apiSource{}, Options{
		SchemaName: filesService,
		TypesCrate: "schemas-" + filesService + "-types",
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate %s: %v", filesService, err)
	}
	if !output.HasFileUploads() || !output.HasFileDownloads() {
		t.Fatalf("HasFileUploads=%v, HasFileDownloads=%v, want both true", output.HasFileUploads(), output.HasFileDownloads())
	}
	if len(output.ManualEndpoints) != 0 {
		t.Fatalf("ManualEndpoints = %+v, want none", output.ManualEndpoints)
	}
	outDir := t.TempDir()
	if err := WriteAPI(output, outDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	interfacesRS, err := os.ReadFile(filepath.Join(outDir, "src", "interfaces.rs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pub files: runtime::UploadedFiles,",
		"Result<runtime::FileDownload, ApiError>",
	} {
		if !strings.Contains(string(interfacesRS), want) {
			t.Errorf("src/interfaces.rs missing %q", want)
		}
	}
	routerRS, err := os.ReadFile(filepath.Join(outDir, "src", "router.rs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pub const UPLOADS: &'static [UploadFieldSpec]",
		"decode_uploads_server",
		"decode_uploads_bytes",
		"required_upload_input",
		"download_bytes_response",
		"FileSpec {",
		`content_types: &["text/html; charset=utf-8"]`,
		`sandbox_allow: &["allow-popups"]`,
	} {
		if !strings.Contains(string(routerRS), want) {
			t.Errorf("src/router.rs missing %q", want)
		}
	}

	// @manualRouteRegistration upload/download operations remain in ManualEndpoints.
	manualSchema, err := loader.LoadService(filepath.Join(fixturesDir, nestedArraysService))
	if err != nil {
		t.Fatalf("load %s: %v", nestedArraysService, err)
	}
	const fileScalar = "Upload.File"
	manualSchema.Scalars[fileScalar] = &ir.ScalarDef{Name: fileScalar, LanguagePrimitive: ir.LanguageString, FileUpload: &ir.FileUploadConfig{}}
	manualSchema.Types["GridUpload"] = &ir.TypeDef{
		Name:   "GridUpload",
		Role:   ir.RoleAPIInput,
		Fields: []*ir.FieldDef{{Name: "file", TypeRef: ir.TypeRef{Name: fileScalar}, Required: true}},
	}
	for _, set := range manualSchema.OperationSets {
		if set.Name != "GridMutations" {
			continue
		}
		set.Operations = append(set.Operations,
			&ir.FieldDef{
				Name:                    "uploadGrid",
				TypeRef:                 ir.TypeRef{Name: "boolean"},
				Required:                true,
				Arguments:               []*ir.ArgumentDef{{Name: "input", TypeRef: ir.TypeRef{Name: "GridUpload"}, Required: true}},
				HTTPMethod:              "POST",
				RestPath:                "grid-uploads",
				ManualRouteRegistration: true,
			},
			&ir.FieldDef{
				Name:                    "exportGrid",
				Required:                true,
				FileDownload:            &ir.FileDownloadDef{ContentType: "text/csv", Filename: "grid.csv"},
				HTTPMethod:              "GET",
				RestPath:                "grid-exports",
				ManualRouteRegistration: true,
			},
		)
	}
	manualOut, err := generateFrom(manualSchema, apiSource{}, Options{
		SchemaName: nestedArraysService,
		TypesCrate: "schemas-" + nestedArraysService + "-types",
		Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate manual file ops: %v", err)
	}
	if len(manualOut.ManualEndpoints) != 2 {
		t.Fatalf("ManualEndpoints = %+v, want 2 manual endpoints", manualOut.ManualEndpoints)
	}
}

// TestFilesAPICrateBuildsAndRoutes compiles and tests the generated Rust API
// crate for fixture-files-api through both build_router (axum) and Api::handle.
func TestFilesAPICrateBuildsAndRoutes(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, filesService))
	if err != nil {
		t.Fatalf("load %s: %v", filesService, err)
	}
	cargoTestAPICrate(t, filesService, schema, "files_routes", filesRouterTest)
}

const filesRouterTest = `use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::{Duration, UNIX_EPOCH};

use async_trait::async_trait;
use axum::body::{to_bytes, Body};
use http::{HeaderMap, HeaderValue, Method, Request, StatusCode};
use serde_json::Value;
use tower::ServiceExt;

use API_CRATE::{
    build_router, runtime, types, Api, Implementations, StatementsExportStatementArgs,
    StatementsImplementation, StatementsImportStatementArgs, StatementsOriginalStatementArgs,
    StatementsPreviewStatementArgs,
};
use RUNTIME_CRATE::{ApiError, Bytes, FileDownload, RequestContext};

#[derive(Default)]
struct State {
    lines: HashMap<String, Vec<String>>,
    names: HashMap<String, String>,
    last: HashMap<String, Bytes>,
    bad_preview_ct: bool,
}

struct Statements {
    state: Mutex<State>,
}

impl Statements {
    fn new() -> Self {
        Self {
            state: Mutex::new(State::default()),
        }
    }
}

#[async_trait]
impl StatementsImplementation for Statements {
    async fn import_statement(
        &self,
        _ctx: RequestContext,
        args: StatementsImportStatementArgs,
    ) -> Result<types::ImportResult, ApiError> {
        let file = args
            .files
            .get("statement")
            .ok_or_else(|| ApiError::bad_request("missing statement"))?;
        let text = String::from_utf8_lossy(&file.bytes);
        let rows: Vec<String> = text.trim().lines().skip(1).map(str::to_owned).collect();
        let count = rows.len() as f64;
        let mut guard = self.state.lock().unwrap();
        let key = args.input.account_id.to_string();
        guard.lines.entry(key.clone()).or_default().extend(rows);
        guard.names.insert(key.clone(), file.filename.clone());
        guard.last.insert(key, file.bytes.clone());
        Ok(types::ImportResult {
            account_id: args.input.account_id,
            filename: file.filename.clone(),
            lines: count,
            receipt: args.files.get("receipt").map(|r| r.filename.clone()),
            note: args.input.note,
        })
    }

    async fn export_statement(
        &self,
        _ctx: RequestContext,
        args: StatementsExportStatementArgs,
    ) -> Result<runtime::FileDownload, ApiError> {
        let guard = self.state.lock().unwrap();
        let key = args.account_id.to_string();
        let rows = guard.lines.get(&key).cloned().unwrap_or_default();
        let csv = format!("date,amount\n{}\n", rows.join("\n"));
        Ok(FileDownload::new(csv))
    }

    async fn original_statement(
        &self,
        _ctx: RequestContext,
        args: StatementsOriginalStatementArgs,
    ) -> Result<runtime::FileDownload, ApiError> {
        let guard = self.state.lock().unwrap();
        let key = args.account_id.to_string();
        let data = guard.last.get(&key).cloned().unwrap_or_default();
        let mut download = FileDownload::new(data);
        if let Some(name) = guard.names.get(&key) {
            download = download.with_filename(name.clone());
        }
        Ok(download)
    }

    async fn preview_statement(
        &self,
        _ctx: RequestContext,
        args: StatementsPreviewStatementArgs,
    ) -> Result<runtime::FileDownload, ApiError> {
        let guard = self.state.lock().unwrap();
        if guard.bad_preview_ct {
            return Ok(FileDownload::new("bad").with_content_type("application/javascript"));
        }
        let key = args.account_id.to_string();
        let data = guard.last.get(&key).cloned().unwrap_or_default();
        let body = format!("<pre>{}</pre>", String::from_utf8_lossy(&data));
        let mut headers = HeaderMap::new();
        headers.insert("vary", HeaderValue::from_static("Cookie"));
        let mut download = FileDownload::new(body)
            .with_content_type("text/html; charset=utf-8")
            .with_filename("statement.html")
            .with_etag("v1")
            .with_last_modified(UNIX_EPOCH + Duration::from_secs(1_772_323_200));
        download.headers = headers;
        Ok(download)
    }
}

type MultipartPart<'a> = (&'a str, Option<&'a str>, Option<&'a str>, &'a [u8]);

fn multipart_body(boundary: &str, parts: &[MultipartPart<'_>]) -> Bytes {
    let mut out = Vec::new();
    for (name, filename_header, content_type, body) in parts {
        out.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
        if let Some(fh) = filename_header {
            out.extend_from_slice(
                format!("Content-Disposition: form-data; name=\"{name}\"; {fh}\r\n").as_bytes(),
            );
        } else {
            out.extend_from_slice(
                format!("Content-Disposition: form-data; name=\"{name}\"\r\n").as_bytes(),
            );
        }
        if let Some(ct) = content_type {
            out.extend_from_slice(format!("Content-Type: {ct}\r\n").as_bytes());
        }
        out.extend_from_slice(b"\r\n");
        out.extend_from_slice(body);
        out.extend_from_slice(b"\r\n");
    }
    out.extend_from_slice(format!("--{boundary}--\r\n").as_bytes());
    Bytes::from(out)
}

#[tokio::test]
async fn uploads_and_downloads_work_on_axum_router_and_direct_api() {
    let statements = Arc::new(Statements::new());
    let impls = Implementations {
        statements: statements.clone(),
    };
    let router = build_router(impls.clone());
    let direct = Api::new(impls);

    let account = "00000000-0000-4000-8000-000000000001";
    let boundary = "----ss-test";
    let ct = format!("multipart/form-data; boundary={boundary}");
    let payload = multipart_body(
        boundary,
        &[
            (
                "data",
                None,
                Some("application/json"),
                format!(r#"{{"accountId":"{account}","note":"march"}}"#).as_bytes(),
            ),
            (
                "statement",
                Some(r#"filename="M_rz.csv"; filename*=UTF-8''M%C3%A4rz.csv"#),
                Some("text/csv"),
                b"date,amount\n2026-03-01,-12.50\n",
            ),
        ],
    );

    // 1. Upload via axum router.
    let req = Request::builder()
        .method(Method::POST)
        .uri("/api/statements")
        .header("content-type", ct.as_str())
        .body(Body::from(payload.clone()))
        .unwrap();
    let resp = router.clone().oneshot(req).await.unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    let body: Value =
        serde_json::from_slice(&to_bytes(resp.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert_eq!(body["data"]["filename"], "M\u{00e4}rz.csv");
    assert_eq!(body["data"]["lines"], 1.0);
    assert_eq!(body["data"]["note"], "march");

    // 2. Upload refusals: wrong extension, over maxBytes, missing file, non-multipart.
    let bad_ext = multipart_body(
        boundary,
        &[
            ("data", None, Some("application/json"), format!(r#"{{"accountId":"{account}"}}"#).as_bytes()),
            ("statement", Some(r#"filename="bad.xlsx""#), Some("text/csv"), b"x"),
        ],
    );
    let resp = router
        .clone()
        .oneshot(
            Request::builder()
                .method(Method::POST)
                .uri("/api/statements")
                .header("content-type", ct.as_str())
                .body(Body::from(bad_ext))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::BAD_REQUEST);
    let problem: Value =
        serde_json::from_slice(&to_bytes(resp.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert_eq!(problem["errors"]["statement"][0]["validator"], "uploadExtension");

    let too_big = multipart_body(
        boundary,
        &[
            ("data", None, Some("application/json"), format!(r#"{{"accountId":"{account}"}}"#).as_bytes()),
            ("statement", Some(r#"filename="big.csv""#), Some("text/csv"), &vec![b'a'; 1025]),
        ],
    );
    let resp = router
        .clone()
        .oneshot(
            Request::builder()
                .method(Method::POST)
                .uri("/api/statements")
                .header("content-type", ct.as_str())
                .body(Body::from(too_big))
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::BAD_REQUEST);
    let problem: Value =
        serde_json::from_slice(&to_bytes(resp.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert_eq!(problem["errors"]["statement"][0]["validator"], "uploadMaxBytes");

    let json_only = Request::builder()
        .method(Method::POST)
        .uri("/api/statements")
        .header("content-type", "application/json")
        .body(Body::from(format!(r#"{{"accountId":"{account}"}}"#)))
        .unwrap();
    let resp = router.clone().oneshot(json_only).await.unwrap();
    assert_eq!(resp.status(), StatusCode::BAD_REQUEST);
    let problem: Value =
        serde_json::from_slice(&to_bytes(resp.into_body(), usize::MAX).await.unwrap()).unwrap();
    assert_eq!(problem["errors"]["statement"][0]["validator"], "required");

    // 3. Export CSV download (schema filename, no-store, nosniff).
    let resp = router
        .clone()
        .oneshot(
            Request::builder()
                .method(Method::GET)
                .uri(format!("/api/statements/{account}/export"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    assert_eq!(resp.headers()["content-type"], "text/csv; charset=utf-8");
    assert_eq!(
        resp.headers()["content-disposition"],
        r#"attachment; filename="statement.csv"; filename*=UTF-8''statement.csv"#
    );
    assert_eq!(resp.headers()["cache-control"], "no-store");
    assert_eq!(resp.headers()["x-content-type-options"], "nosniff");
    let bytes = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    assert_eq!(bytes.as_ref(), b"date,amount\n2026-03-01,-12.50\n");

    // 4. Original download with UTF-8 filename*.
    let resp = router
        .clone()
        .oneshot(
            Request::builder()
                .method(Method::GET)
                .uri(format!("/api/statements/{account}/original"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    assert_eq!(resp.headers()["content-type"], "application/octet-stream");
    assert_eq!(
        resp.headers()["content-disposition"],
        r#"attachment; filename="M_rz.csv"; filename*=UTF-8''M%C3%A4rz.csv"#
    );

    // 5. Preview download: inline, sandbox, contentTypes, ETag, Last-Modified, 304.
    let resp = router
        .clone()
        .oneshot(
            Request::builder()
                .method(Method::GET)
                .uri(format!("/api/statements/{account}/preview"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(resp.status(), StatusCode::OK);
    assert_eq!(resp.headers()["content-type"], "text/html; charset=utf-8");
    assert_eq!(
        resp.headers()["content-disposition"],
        r#"inline; filename="statement.html"; filename*=UTF-8''statement.html"#
    );
    assert_eq!(resp.headers()["content-security-policy"], "sandbox allow-popups");
    assert_eq!(resp.headers()["cross-origin-resource-policy"], "same-origin");
    assert_eq!(resp.headers()["cache-control"], "private, no-cache");
    assert_eq!(resp.headers()["etag"], r#""v1""#);
    assert_eq!(resp.headers()["last-modified"], "Sun, 01 Mar 2026 00:00:00 GMT");
    assert_eq!(resp.headers()["vary"], "Cookie");

    let not_mod = router
        .clone()
        .oneshot(
            Request::builder()
                .method(Method::GET)
                .uri(format!("/api/statements/{account}/preview"))
                .header("if-none-match", r#"W/"v1""#)
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(not_mod.status(), StatusCode::NOT_MODIFIED);
    assert!(not_mod.headers().get("content-type").is_none());
    assert!(to_bytes(not_mod.into_body(), usize::MAX).await.unwrap().is_empty());

    // 6. Direct hostless Api::handle also decodes multipart uploads and answers FileDownload + 304.
    let direct_upload = direct
        .handle(
            Request::builder()
                .method(Method::POST)
                .uri("/api/statements")
                .header("content-type", ct.as_str())
                .body(payload)
                .unwrap(),
        )
        .await;
    assert_eq!(direct_upload.status(), StatusCode::OK);
    let direct_304 = direct
        .handle(
            Request::builder()
                .method(Method::GET)
                .uri(format!("/api/statements/{account}/preview"))
                .header("if-modified-since", "Sun, 01 Mar 2026 00:00:00 GMT")
                .body(Bytes::new())
                .unwrap(),
        )
        .await;
    assert_eq!(direct_304.status(), StatusCode::NOT_MODIFIED);
    assert!(direct_304.body().is_empty());

    // 7. Unlisted media type from implementation is 500 problem+json.
    statements.state.lock().unwrap().bad_preview_ct = true;
    let bad = router
        .oneshot(
            Request::builder()
                .method(Method::GET)
                .uri(format!("/api/statements/{account}/preview"))
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(bad.status(), StatusCode::INTERNAL_SERVER_ERROR);
    assert_eq!(bad.headers()["content-type"], "application/problem+json");
}
`

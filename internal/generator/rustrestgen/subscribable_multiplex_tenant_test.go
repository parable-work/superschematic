package rustrestgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestMultiplexSocketTenantRustLive serves fixture-api with host tenancy and
// a multiplexed socket, and drives the socket over real connections (#923,
// #927): the upgrade passes the router's tenant layer, so the caller check
// when a SUB opens sees the socket's TenantContext in the upgrade's parts,
// as the identity service's membership check reads it. A member's SUB is
// checked and read in the tenant, a non-member's is refused (the socket ends
// with 4401 "forbidden") before its read runs, and an unknown host's upgrade
// is refused with the routes' 404.
func TestMultiplexSocketTenantRustLive(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}
	withoutEncryption(schema)
	withSubscribableGetTenant(schema)
	failClosed := true
	schema.Tenancy = &ir.TenancyConfig{Resolve: ir.TenancyResolveHost, FailClosedOnUnknownHost: &failClosed}
	cargoTestAPICrateWith(t, "fixture-api", schema, "multiplex_tenant_live", multiplexTenantRouterTest, cargoOptions{
		subscriptions: &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
	})
}

const multiplexTenantRouterTest = `use std::collections::{HashMap, HashSet};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use API_CRATE::{
    build_router_with, types, Implementations, RouterOptions, SessionImplementation,
    TenantCreateTenantArgs, TenantGetTenantArgs, TenantImplementation, TenantListTenantsArgs,
    TenantUpdateSecretArgs,
};
use RUNTIME_CRATE::subscribe::SubscriptionHub;
use RUNTIME_CRATE::subscribe_ws::{decode_ws_frame, ws_accept_key};
use RUNTIME_CRATE::tenancy::{current_tenant, tenant_from_parts, TenantResolutionConfig};
use RUNTIME_CRATE::{bearer_token, ApiError, Authenticator, Principal, RequestContext};
use async_trait::async_trait;
use axum::http::request::Parts;
use serde_json::json;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;

/// The tenants the caller was checked in, None for none.
type Checks = Arc<Mutex<Vec<Option<String>>>>;

/// As the identity service's authenticator: the tenant is the one the
/// request's parts carry, and a caller who is not its member is refused.
struct MemberAuth {
    members: HashSet<&'static str>,
    checked: Checks,
}

#[async_trait]
impl Authenticator for MemberAuth {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        let tenant = tenant_from_parts(request).map(|t| t.tenant_id().to_owned());
        self.checked.lock().unwrap().push(tenant.clone());
        if let Some(tenant) = tenant.as_deref() {
            if !self.members.contains(tenant) {
                return Err(ApiError::forbidden("not a member of the tenant"));
            }
        }
        Ok(bearer_token(&request.headers).map(|token| {
            let (subject, permissions) = token.split_once(':').unwrap_or((token, ""));
            Principal::new(subject, permissions.split(',').filter(|p| !p.is_empty()))
        }))
    }
}

/// getTenant answers the tenant its read ran in.
struct StubTenants {
    reads: Arc<Mutex<Vec<Option<String>>>>,
}

fn view(id: types::IdentityUUID, name: &str) -> types::TenantView {
    types::TenantView {
        id,
        name: name.to_string(),
        user_count: 1.0,
        internal_debug_label: String::new(),
    }
}

fn uuid(text: &str) -> types::IdentityUUID {
    serde_json::from_value(json!(text)).unwrap()
}

#[async_trait]
impl SessionImplementation for StubTenants {
    async fn current_tenant(&self, _ctx: RequestContext) -> Result<types::TenantView, ApiError> {
        Ok(view(uuid("0"), "me"))
    }
}

#[async_trait]
impl TenantImplementation for StubTenants {
    async fn list_tenants(
        &self,
        _ctx: RequestContext,
        _args: TenantListTenantsArgs,
    ) -> Result<Vec<types::TenantView>, ApiError> {
        Ok(Vec::new())
    }
    async fn create_tenant(
        &self,
        _ctx: RequestContext,
        args: TenantCreateTenantArgs,
    ) -> Result<types::TenantView, ApiError> {
        Ok(view(uuid("1"), &args.input.name))
    }
    async fn get_tenant(
        &self,
        _ctx: RequestContext,
        args: TenantGetTenantArgs,
    ) -> Result<types::TenantView, ApiError> {
        let tenant = current_tenant().map(|t| t.tenant_id().to_owned());
        self.reads.lock().unwrap().push(tenant.clone());
        Ok(view(args.id, tenant.as_deref().unwrap_or("none")))
    }
    async fn update_secret(
        &self,
        _ctx: RequestContext,
        args: TenantUpdateSecretArgs,
    ) -> Result<types::TenantView, ApiError> {
        Ok(view(args.id, &args.secret))
    }
}

fn masked(opcode: u8, payload: &[u8]) -> Vec<u8> {
    let mask = [0x5au8, 0x01, 0xa5, 0x10];
    let mut out = vec![0x80 | opcode, 0x80 | payload.len() as u8];
    out.extend_from_slice(&mask);
    out.extend(payload.iter().enumerate().map(|(i, b)| b ^ mask[i % 4]));
    out
}

struct Socket {
    stream: TcpStream,
    buffer: Vec<u8>,
}

/// Asks for the socket on host, and answers the response's head and the
/// connection.
async fn upgrade(addr: std::net::SocketAddr, host: &str) -> (String, TcpStream) {
    let mut stream = TcpStream::connect(addr).await.unwrap();
    let key = "x3JJHMbDL1EzLkh9GBhXDw==";
    stream
        .write_all(
            format!(
                "GET /api/subscriptions HTTP/1.1\r\nHost: {host}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer u1:tenants.read\r\n\r\n"
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    let mut head = Vec::new();
    while !head.ends_with(b"\r\n\r\n") {
        let mut byte = [0u8; 1];
        tokio::time::timeout(Duration::from_secs(5), stream.read_exact(&mut byte))
            .await
            .expect("a response head in time")
            .unwrap();
        head.push(byte[0]);
    }
    let head = String::from_utf8(head).unwrap().to_ascii_lowercase();
    if head.starts_with("http/1.1 101") {
        let accept = format!("sec-websocket-accept: {}", ws_accept_key(key).to_ascii_lowercase());
        assert!(head.contains(&accept), "{head}");
    }
    (head, stream)
}

impl Socket {
    async fn open(addr: std::net::SocketAddr, host: &str) -> Socket {
        let (head, stream) = upgrade(addr, host).await;
        assert!(head.starts_with("http/1.1 101"), "{head}");
        Socket { stream, buffer: Vec::new() }
    }

    async fn send(&mut self, text: &str) {
        self.stream.write_all(&masked(0x1, text.as_bytes())).await.unwrap();
    }

    async fn frame(&mut self) -> (u8, Vec<u8>) {
        loop {
            if let Some((opcode, payload, used)) = decode_ws_frame(&self.buffer) {
                self.buffer.drain(..used);
                return (opcode, payload);
            }
            let mut chunk = [0u8; 4096];
            let read = tokio::time::timeout(Duration::from_secs(5), self.stream.read(&mut chunk))
                .await
                .expect("a frame in time")
                .unwrap();
            assert!(read > 0, "the server closed the connection");
            self.buffer.extend_from_slice(&chunk[..read]);
        }
    }

    async fn json(&mut self) -> serde_json::Value {
        let (opcode, payload) = self.frame().await;
        assert_eq!(opcode, 0x1, "{}", String::from_utf8_lossy(&payload));
        serde_json::from_slice(&payload).unwrap()
    }
}

#[tokio::test]
async fn multiplex_socket_runs_in_the_tenant_its_upgrade_resolved() {
    let tenant_id = "11111111-1111-4111-8111-111111111111";
    let checked: Checks = Arc::new(Mutex::new(Vec::new()));
    let reads = Arc::new(Mutex::new(Vec::new()));
    let hub = SubscriptionHub::new();
    let stub = Arc::new(StubTenants { reads: Arc::clone(&reads) });
    let hosts: HashMap<String, String> = [
        ("alpha.example.test".to_owned(), "tenant-alpha".to_owned()),
        ("beta.example.test".to_owned(), "tenant-beta".to_owned()),
    ]
    .into_iter()
    .collect();
    let impls = Implementations {
        session: stub.clone(),
        tenant: stub,
        authenticator: Arc::new(MemberAuth {
            members: ["tenant-alpha"].into_iter().collect(),
            checked: Arc::clone(&checked),
        }),
        tenancy: TenantResolutionConfig::host(Arc::new(hosts)),
    };
    let options = RouterOptions {
        subscriptions: hub.clone(),
        ..RouterOptions::default()
    };
    let app = build_router_with(impls, options);
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        axum::serve(listener, app).await.unwrap();
    });
    let sub = format!(r#"["SUB","s1","getTenant",{{"id":"{tenant_id}","includeArchived":false}}]"#);
    let alpha = Some("tenant-alpha".to_owned());
    let beta = Some("tenant-beta".to_owned());

    // 1. A member's SUB: checked in alpha when it opens, then by its run's
    // route, and read in alpha.
    let mut socket = Socket::open(addr, "alpha.example.test").await;
    socket.send(&sub).await;
    let snapshot = socket.json().await;
    assert_eq!(snapshot["type"], "snapshot", "{snapshot}");
    assert_eq!(snapshot["data"]["name"], "tenant-alpha", "{snapshot}");
    assert_eq!(socket.json().await["type"], "eose");
    assert_eq!(*checked.lock().unwrap(), vec![alpha.clone(), alpha.clone()]);
    assert_eq!(*reads.lock().unwrap(), vec![alpha.clone()]);

    // 2. A non-member's SUB is refused by the check in beta when it opens,
    // which ends the socket with 4401: its read never runs.
    checked.lock().unwrap().clear();
    let mut refused = Socket::open(addr, "beta.example.test").await;
    refused.send(&sub).await;
    let (opcode, payload) = refused.frame().await;
    assert_eq!(opcode, 0x8, "{}", String::from_utf8_lossy(&payload));
    assert_eq!(u16::from_be_bytes([payload[0], payload[1]]), 4401);
    assert_eq!(&payload[2..], b"forbidden");
    assert_eq!(*checked.lock().unwrap(), vec![beta]);
    assert_eq!(*reads.lock().unwrap(), vec![alpha]);

    // 3. An unknown host's upgrade is the routes' uniform 404.
    let (head, _stream) = upgrade(addr, "gamma.example.test").await;
    assert!(head.starts_with("http/1.1 404"), "{head}");
    hub.close();
}
`

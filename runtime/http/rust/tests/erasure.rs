use std::collections::{BTreeMap, BTreeSet};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use async_trait::async_trait;
use serde_json::{json, Value};
use superschematic_http_runtime::erasure::{
    acquire_serving_write, chunk_digest, inventory_digest, now_ms, DbChunkPayload, DeletionStore,
    ErasureApproval, ErasureError, ErasureExecutor, ErasureRequest, ErasureStage, ErasureStoreKind,
    GuardOptions, LateRows, LeaseStore, ManifestChunk, ObjectPurger, Operations, RootConfig,
    RootRef, ServingWriteLease, TablePlan, WorkLease,
};
use superschematic_http_runtime::{ApiError, Principal};

#[derive(Default)]
struct State {
    requests: BTreeMap<String, ErasureRequest>,
    chunks: BTreeMap<String, Vec<ManifestChunk>>,
    leases: BTreeMap<String, ServingWriteLease>,
    rows: BTreeMap<String, BTreeMap<String, (String, Option<String>)>>,
    renewals: usize,
    fail_next_heartbeat: bool,
}

#[derive(Default)]
struct MemStore {
    state: Mutex<State>,
}

#[async_trait]
impl LeaseStore for MemStore {
    async fn acquire_serving_lease(
        &self,
        root: &RootRef,
        operation: &str,
        holder: &str,
        ttl: Duration,
    ) -> Result<ServingWriteLease, ErasureError> {
        let mut s = self.state.lock().unwrap();
        if s.requests.values().any(|r| {
            r.root_type == root.root_type && r.root_id == root.root_id && r.stage.is_fenced()
        }) {
            return Err(ErasureError::RootFenced(
                "root is fenced for erasure".into(),
            ));
        }
        let now = now_ms();
        let lease = ServingWriteLease {
            id: uuid::Uuid::new_v4().to_string(),
            root_type: root.root_type.clone(),
            root_id: root.root_id.clone(),
            operation: operation.to_owned(),
            holder: holder.to_owned(),
            expires_at_ms: now + ttl.as_millis() as u64,
            released_at_ms: None,
            created_at_ms: now,
        };
        s.leases.insert(lease.id.clone(), lease.clone());
        Ok(lease)
    }

    async fn renew_serving_lease(
        &self,
        lease_id: &str,
        root: &RootRef,
        ttl: Duration,
    ) -> Result<u64, ErasureError> {
        let mut s = self.state.lock().unwrap();
        if s.requests.values().any(|r| {
            r.root_type == root.root_type && r.root_id == root.root_id && r.stage.is_fenced()
        }) {
            return Err(ErasureError::RootFenced("root fenced".into()));
        }
        if s.fail_next_heartbeat {
            return Err(ErasureError::Store("simulated network partition".into()));
        }
        let now = now_ms();
        let next = now + ttl.as_millis() as u64;
        let lease = s
            .leases
            .get_mut(lease_id)
            .ok_or_else(|| ErasureError::LeaseLost("missing lease".into()))?;
        if lease.released_at_ms.is_some() || lease.expires_at_ms <= now {
            return Err(ErasureError::LeaseLost("expired lease".into()));
        }
        lease.expires_at_ms = next;
        s.renewals += 1;
        Ok(next)
    }

    async fn release_serving_lease(&self, lease_id: &str) -> Result<(), ErasureError> {
        let mut s = self.state.lock().unwrap();
        if let Some(l) = s.leases.get_mut(lease_id) {
            if l.released_at_ms.is_none() {
                l.released_at_ms = Some(now_ms());
            }
        }
        Ok(())
    }

    async fn is_serving_lease_alive(
        &self,
        lease_id: &str,
        root: &RootRef,
    ) -> Result<bool, ErasureError> {
        let s = self.state.lock().unwrap();
        if s.requests.values().any(|r| {
            r.root_type == root.root_type && r.root_id == root.root_id && r.stage.is_fenced()
        }) {
            return Ok(false);
        }
        let now = now_ms();
        Ok(s.leases
            .get(lease_id)
            .is_some_and(|l| l.released_at_ms.is_none() && l.expires_at_ms > now))
    }

    async fn is_root_fenced(&self, root: &RootRef) -> Result<bool, ErasureError> {
        let s = self.state.lock().unwrap();
        Ok(s.requests.values().any(|r| {
            r.root_type == root.root_type && r.root_id == root.root_id && r.stage.is_fenced()
        }))
    }

    async fn reap_expired_serving_leases(&self, root: &RootRef) -> Result<u64, ErasureError> {
        let mut s = self.state.lock().unwrap();
        let now = now_ms();
        let mut active = 0u64;
        for l in s.leases.values_mut() {
            if l.root_type != root.root_type
                || l.root_id != root.root_id
                || l.released_at_ms.is_some()
            {
                continue;
            }
            if l.expires_at_ms <= now {
                l.released_at_ms = Some(now);
            } else {
                active += 1;
            }
        }
        Ok(active)
    }
}

#[async_trait]
impl DeletionStore for MemStore {
    async fn submit_request(
        &self,
        request_id: &str,
        root: &RootRef,
        requested_by: Option<&str>,
        mediating_actor: Option<&str>,
    ) -> Result<(ErasureRequest, bool), ErasureError> {
        let mut s = self.state.lock().unwrap();
        if let Some(existing) = s.requests.get(request_id) {
            if existing.root_type == root.root_type && existing.root_id == root.root_id {
                return Ok((existing.clone(), false));
            }
            return Err(ErasureError::Conflict(
                "request id belongs to another root".into(),
            ));
        }
        if s.requests.values().any(|r| {
            r.root_type == root.root_type
                && r.root_id == root.root_id
                && !matches!(r.stage, ErasureStage::Aborted | ErasureStage::Deleted)
        }) {
            return Err(ErasureError::Conflict(
                "active request already exists".into(),
            ));
        }
        let now = now_ms();
        let req = ErasureRequest {
            id: request_id.to_owned(),
            root_type: root.root_type.clone(),
            root_id: root.root_id.clone(),
            stage: ErasureStage::Submitted,
            requested_by: requested_by.map(ToOwned::to_owned),
            mediating_actor: mediating_actor.map(ToOwned::to_owned),
            inventory_digest: None,
            approved_by: None,
            approved_at_ms: None,
            lease_holder: None,
            lease_generation: 0,
            lease_expires_at_ms: None,
            diagnostic: None,
            created_at_ms: now,
            updated_at_ms: now,
            aborted_at_ms: None,
            completed_at_ms: None,
        };
        s.requests.insert(req.id.clone(), req.clone());
        Ok((req, true))
    }

    async fn get_request(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
        let s = self.state.lock().unwrap();
        s.requests
            .get(request_id)
            .cloned()
            .ok_or_else(|| ErasureError::NotFound("request not found".into()))
    }

    async fn claim_work_lease(
        &self,
        request_id: &str,
        holder: &str,
        ttl: Duration,
    ) -> Result<WorkLease, ErasureError> {
        let mut s = self.state.lock().unwrap();
        let req = s
            .requests
            .get_mut(request_id)
            .ok_or_else(|| ErasureError::NotFound("request not found".into()))?;
        req.lease_generation += 1;
        req.lease_holder = Some(holder.to_owned());
        let exp = now_ms() + ttl.as_millis() as u64;
        req.lease_expires_at_ms = Some(exp);
        Ok(WorkLease {
            request_id: request_id.to_owned(),
            holder: holder.to_owned(),
            generation: req.lease_generation,
            expires_at_ms: exp,
        })
    }

    async fn transition_stage(
        &self,
        lease: &WorkLease,
        from: ErasureStage,
        to: ErasureStage,
        digest: Option<&str>,
        diagnostic: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError> {
        let mut s = self.state.lock().unwrap();
        let req = s
            .requests
            .get_mut(&lease.request_id)
            .ok_or_else(|| ErasureError::NotFound("request not found".into()))?;
        if req.stage != from || req.lease_generation != lease.generation {
            return Err(ErasureError::WorkLeaseLost("lease lost".into()));
        }
        let now = now_ms();
        req.stage = to;
        if let Some(d) = digest {
            req.inventory_digest = Some(d.to_owned());
        }
        if let Some(diag) = diagnostic {
            req.diagnostic = Some(diag.to_owned());
        }
        if to == ErasureStage::Deleted {
            req.completed_at_ms = Some(now);
        }
        req.updated_at_ms = now;
        Ok(req.clone())
    }

    async fn await_fence_writers(
        &self,
        _lease: &WorkLease,
        _tables: &[String],
    ) -> Result<u64, ErasureError> {
        Ok(0)
    }

    async fn amend_manifest(
        &self,
        lease: &WorkLease,
        stage: ErasureStage,
        chunks: &[ManifestChunk],
        digest: &str,
        diagnostic: &str,
    ) -> Result<ErasureRequest, ErasureError> {
        self.write_manifest_chunks(lease, chunks).await?;
        self.transition_stage(lease, stage, stage, Some(digest), Some(diagnostic))
            .await?;
        let mut s = self.state.lock().unwrap();
        let req = s.requests.get_mut(&lease.request_id).unwrap();
        req.approved_by = None;
        req.approved_at_ms = None;
        Ok(req.clone())
    }

    async fn write_manifest_chunks(
        &self,
        lease: &WorkLease,
        chunks: &[ManifestChunk],
    ) -> Result<(), ErasureError> {
        let mut s = self.state.lock().unwrap();
        let list = s.chunks.entry(lease.request_id.clone()).or_default();
        for ch in chunks {
            if !list
                .iter()
                .any(|e| e.store_kind == ch.store_kind && e.chunk_seq == ch.chunk_seq)
            {
                list.push(ch.clone());
            }
        }
        Ok(())
    }

    async fn list_manifest_chunks(
        &self,
        request_id: &str,
    ) -> Result<Vec<ManifestChunk>, ErasureError> {
        let s = self.state.lock().unwrap();
        Ok(s.chunks.get(request_id).cloned().unwrap_or_default())
    }

    async fn mark_chunk_purged(
        &self,
        lease: &WorkLease,
        chunk_id: &str,
    ) -> Result<(), ErasureError> {
        let mut s = self.state.lock().unwrap();
        if let Some(list) = s.chunks.get_mut(&lease.request_id) {
            for ch in list.iter_mut() {
                if ch.id == chunk_id {
                    ch.purged_at_ms = Some(now_ms());
                }
            }
        }
        Ok(())
    }

    async fn record_diagnostic(
        &self,
        lease: &WorkLease,
        diagnostic: &str,
    ) -> Result<(), ErasureError> {
        let mut s = self.state.lock().unwrap();
        if let Some(req) = s.requests.get_mut(&lease.request_id) {
            req.diagnostic = Some(diagnostic.to_owned());
        }
        Ok(())
    }

    async fn approve_request(
        &self,
        request_id: &str,
        digest: &str,
        approved_by: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError> {
        let mut s = self.state.lock().unwrap();
        let req = s
            .requests
            .get_mut(request_id)
            .ok_or_else(|| ErasureError::NotFound("request not found".into()))?;
        let Some(ref expected) = req.inventory_digest else {
            return Err(ErasureError::Conflict("not inventoried".into()));
        };
        if expected != digest {
            return Err(ErasureError::DigestMismatch("digest mismatch".into()));
        }
        if req.stage == ErasureStage::Approved {
            return Ok(req.clone());
        }
        if req.stage == ErasureStage::Inventoried {
            req.stage = ErasureStage::Approved;
        } else if !req.stage.may_amend() || req.approved_at_ms.is_some() {
            return Err(ErasureError::Conflict("not in inventoried stage".into()));
        }
        let now = now_ms();
        req.approved_by = approved_by.map(ToOwned::to_owned);
        req.approved_at_ms = Some(now);
        req.updated_at_ms = now;
        Ok(req.clone())
    }

    async fn abort_request(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
        let mut s = self.state.lock().unwrap();
        let req = s
            .requests
            .get_mut(request_id)
            .ok_or_else(|| ErasureError::NotFound("request not found".into()))?;
        if req.stage == ErasureStage::Aborted {
            return Ok(req.clone());
        }
        if !req.stage.is_abortable() {
            return Err(ErasureError::Irreversible("erasure is irreversible".into()));
        }
        let now = now_ms();
        req.stage = ErasureStage::Aborted;
        req.aborted_at_ms = Some(now);
        req.updated_at_ms = now;
        Ok(req.clone())
    }

    async fn snapshot_table_keys(
        &self,
        table: &TablePlan,
        root_id: &str,
    ) -> Result<Vec<String>, ErasureError> {
        let s = self.state.lock().unwrap();
        Ok(s.rows
            .get(&table.table_name)
            .map(|tbl| {
                tbl.iter()
                    .filter(|(_, (rid, _))| rid == root_id)
                    .map(|(k, _)| k.clone())
                    .collect()
            })
            .unwrap_or_default())
    }

    async fn purge_db_chunk(
        &self,
        _request_id: &str,
        payload: &DbChunkPayload,
        _reference_tables: &[String],
        _children: &[TablePlan],
    ) -> Result<Vec<LateRows>, ErasureError> {
        let mut s = self.state.lock().unwrap();
        if let Some(tbl) = s.rows.get_mut(&payload.table_name) {
            for k in &payload.keys {
                if payload.retain {
                    if let Some(entry) = tbl.get_mut(k) {
                        entry.0.clear();
                        entry.1 = None;
                    }
                } else {
                    tbl.remove(k);
                }
            }
        }
        Ok(Vec::new())
    }
}

struct MemObjects {
    keys: Mutex<BTreeSet<String>>,
}

#[async_trait]
impl ObjectPurger for MemObjects {
    async fn list_objects(
        &self,
        _root: &RootRef,
        prefix: &str,
    ) -> Result<Vec<String>, ErasureError> {
        let g = self.keys.lock().unwrap();
        Ok(g.iter()
            .filter(|k| k.starts_with(prefix))
            .cloned()
            .collect())
    }

    async fn delete_objects(&self, _root: &RootRef, keys: &[String]) -> Result<(), ErasureError> {
        let mut g = self.keys.lock().unwrap();
        for k in keys {
            g.remove(k);
        }
        Ok(())
    }
}

#[tokio::test]
async fn serving_write_guard_heartbeat_cancellation_and_fence_refusal() {
    let store = Arc::new(MemStore::default());
    let root = RootRef {
        root_type: "Workspace".into(),
        root_id: uuid::Uuid::new_v4().to_string(),
    };

    // 1. Heartbeat renewal extends expires_at during in-flight work and releases on finish.
    let guard = acquire_serving_write(
        store.clone(),
        root.clone(),
        "bucket.put",
        GuardOptions {
            ttl: Duration::from_millis(120),
            heartbeat_interval: Duration::from_millis(25),
            holder: "test-replica".into(),
        },
    )
    .await
    .expect("acquire");
    let lease_id = guard.lease().id.clone();
    let initial_expiry = guard.lease().expires_at_ms;

    let res = guard
        .protect(|token| async move {
            tokio::time::sleep(Duration::from_millis(90)).await;
            assert!(!token.is_cancelled());
            Ok("done")
        })
        .await
        .expect("protect");
    assert_eq!(res, "done");
    {
        let s = store.state.lock().unwrap();
        assert!(s.renewals >= 2, "expected >=2 renewals, got {}", s.renewals);
        let saved = s.leases.get(&lease_id).unwrap();
        assert!(saved.expires_at_ms > initial_expiry);
        assert!(saved.released_at_ms.is_some());
    }

    // 2. Heartbeat loss fires CancellationToken and aborts protect().
    let guard2 = acquire_serving_write(
        store.clone(),
        root.clone(),
        "bucket.upload",
        GuardOptions {
            ttl: Duration::from_millis(200),
            heartbeat_interval: Duration::from_millis(20),
            holder: "test-replica".into(),
        },
    )
    .await
    .expect("acquire2");
    store.state.lock().unwrap().fail_next_heartbeat = true;
    let err = guard2
        .protect(|token| async move {
            token.cancelled().await;
            Ok(())
        })
        .await
        .unwrap_err();
    assert!(matches!(err, ErasureError::LeaseLost(_)), "got {err:?}");

    // 3. Immediate refusal once fenced (maps to HTTP 403 root_fenced).
    store.state.lock().unwrap().fail_next_heartbeat = false;
    let req_id = uuid::Uuid::new_v4().to_string();
    store
        .submit_request(&req_id, &root, None, None)
        .await
        .unwrap();
    let wl = store
        .claim_work_lease(&req_id, "w1", Duration::from_secs(10))
        .await
        .unwrap();
    store
        .transition_stage(
            &wl,
            ErasureStage::Submitted,
            ErasureStage::Fenced,
            None,
            None,
        )
        .await
        .unwrap();

    let fenced_err = acquire_serving_write(
        store.clone(),
        root.clone(),
        "attachments.beginUpload",
        GuardOptions::default(),
    )
    .await
    .err()
    .expect("expected fenced error");
    assert!(matches!(fenced_err, ErasureError::RootFenced(_)));
    let api_err: ApiError = fenced_err.into();
    assert_eq!(api_err.status.as_u16(), 403);
    assert_eq!(api_err.code, "root_fenced");
}

#[tokio::test]
async fn staged_executor_lifecycle_drain_crash_resume_and_abort() {
    let store = Arc::new(MemStore::default());
    let ws_a = uuid::Uuid::new_v4().to_string();
    let ws_b = uuid::Uuid::new_v4().to_string();

    {
        let mut s = store.state.lock().unwrap();
        let proj = s.rows.entry("project".into()).or_default();
        proj.insert("p1".into(), (ws_a.clone(), None));
        proj.insert("p2".into(), (ws_a.clone(), None));
        proj.insert("pB".into(), (ws_b.clone(), None));
        let audit = s.rows.entry("access_entry".into()).or_default();
        audit.insert("a1".into(), (ws_a.clone(), Some("secret".into())));
        audit.insert("aB".into(), (ws_b.clone(), Some("keep".into())));
    }

    let objects = Arc::new(MemObjects {
        keys: Mutex::new(BTreeSet::from([
            format!("tenants/{ws_a}/doc.pdf"),
            format!("tenants/{ws_a}/pending.bin"),
            format!("tenants/{ws_b}/keep.pdf"),
        ])),
    });

    let cfg = RootConfig {
        root_type: "Workspace".into(),
        approval: ErasureApproval::Required,
        settle_delay_seconds: 0,
        tenant: true,
        tables: vec![
            TablePlan {
                type_name: "Project".into(),
                table_name: "project".into(),
                pk_column: "id".into(),
                path: Vec::new(),
                retain: false,
                clear_column: None,
                anonymize_cols: Vec::new(),
                detach_cols: Vec::new(),
                versioned: false,
                history_table: None,
                searchable: false,
            },
            TablePlan {
                type_name: "AccessEntry".into(),
                table_name: "access_entry".into(),
                pk_column: "id".into(),
                path: Vec::new(),
                retain: true,
                clear_column: Some("tenant_id".into()),
                anonymize_cols: vec!["actor_note".into()],
                detach_cols: Vec::new(),
                versioned: false,
                history_table: None,
                searchable: false,
            },
        ],
        reference_tables: Vec::new(),
        max_chunk_size: 1,
    };

    let exec =
        ErasureExecutor::new(store.clone(), vec![cfg.clone()]).with_object_purger(objects.clone());

    let root_a = RootRef {
        root_type: "Workspace".into(),
        root_id: ws_a.clone(),
    };
    let mut inflight = acquire_serving_write(
        store.clone(),
        root_a.clone(),
        "attachments.beginUpload",
        GuardOptions {
            ttl: Duration::from_secs(5),
            heartbeat_interval: Duration::from_secs(2),
            holder: "uploader".into(),
        },
    )
    .await
    .unwrap();

    let req_id = uuid::Uuid::new_v4().to_string();
    exec.submit(&req_id, &root_a, None, None).await.unwrap();
    let inv_step = exec.step(&req_id).await.unwrap();
    assert_eq!(inv_step.request.stage, ErasureStage::Inventoried);
    let digest = inv_step.request.inventory_digest.unwrap();

    let inv = exec.inventory(&req_id).await.unwrap();
    assert_eq!(inventory_digest(&inv.chunks), digest);
    assert_eq!(
        chunk_digest(ErasureStoreKind::Bucket, 0, br#"{"keys":["a"]}"#).len(),
        64
    );

    // Wrong digest rejected with 409 digest_mismatch.
    assert!(matches!(
        exec.approve(&req_id, "wrong", None).await,
        Err(ErasureError::DigestMismatch(_))
    ));
    exec.approve(&req_id, &digest, None).await.unwrap();

    // Blocked in fenced waiting on active upload lease!
    let wait = exec.advance_all(&req_id).await.unwrap();
    assert_eq!(wait.request.stage, ErasureStage::Fenced);
    assert!(wait.waiting_drain);
    assert_eq!(wait.active_leases, 1);

    // Release lease, crash after first chunk, confirm abort returns 409 in purging, then resume!
    inflight.release().await.unwrap();
    let seen = Arc::new(Mutex::new(0usize));
    let seen_hook = seen.clone();
    let crashing = ErasureExecutor::new(store.clone(), vec![cfg])
        .with_object_purger(objects.clone())
        .with_after_chunk_hook(move |_| {
            let mut n = seen_hook.lock().unwrap();
            *n += 1;
            if *n == 1 {
                return Err(ErasureError::Store("simulated crash".into()));
            }
            Ok(())
        });
    assert!(crashing.advance_all(&req_id).await.is_err());
    assert_eq!(
        exec.status(&req_id).await.unwrap().stage,
        ErasureStage::Purging
    );

    let abort_err = exec.abort(&req_id).await.unwrap_err();
    assert!(matches!(abort_err, ErasureError::Irreversible(_)));
    let api_abort: ApiError = abort_err.into();
    assert_eq!(api_abort.status.as_u16(), 409);
    assert_eq!(api_abort.code, "erasure_irreversible");

    let final_res = exec.advance_all(&req_id).await.unwrap();
    assert_eq!(final_res.request.stage, ErasureStage::Deleted);

    // Verify ws_a purged/anonymized and ws_b untouched.
    {
        let keys = objects.keys.lock().unwrap();
        assert!(!keys.contains(&format!("tenants/{ws_a}/doc.pdf")));
        assert!(!keys.contains(&format!("tenants/{ws_a}/pending.bin")));
        assert!(keys.contains(&format!("tenants/{ws_b}/keep.pdf")));
    }
    {
        let s = store.state.lock().unwrap();
        let proj = s.rows.get("project").unwrap();
        assert!(!proj.contains_key("p1"));
        assert!(!proj.contains_key("p2"));
        assert!(proj.contains_key("pB"));
        let audit = s.rows.get("access_entry").unwrap();
        assert_eq!(audit.get("a1").unwrap().1, None);
        assert_eq!(audit.get("aB").unwrap().1.as_deref(), Some("keep"));
    }
}

// Every erasure error answers with the status and code the Go and
// TypeScript runtimes answer it with.
#[test]
fn erasure_errors_answer_the_shared_status_and_code() {
    let cases = [
        (ErasureError::RootFenced("x".into()), 403, "root_fenced"),
        (
            ErasureError::Irreversible("x".into()),
            409,
            "erasure_irreversible",
        ),
        (ErasureError::Conflict("x".into()), 409, "conflict"),
        (
            ErasureError::DigestMismatch("x".into()),
            409,
            "digest_mismatch",
        ),
        (
            ErasureError::LeaseLost("x".into()),
            503,
            "serving_lease_lost",
        ),
        (ErasureError::WorkLeaseLost("x".into()), 409, "conflict"),
        (ErasureError::NotFound("x".into()), 404, "not_found"),
        (ErasureError::Store("x".into()), 500, "internal_error"),
    ];
    for (err, status, code) in cases {
        let what = format!("{err:?}");
        let api: ApiError = err.into();
        assert_eq!(api.status.as_u16(), status, "{what}");
        assert_eq!(api.code, code, "{what}");
    }
}

// Operations takes a UUID in either form and answers base62, keeps an
// actor whose id is one, and knows no request of another root.
#[tokio::test]
async fn operations_convert_ids_and_keep_to_their_root() {
    const REQUEST: &str = "123e4567-e89b-12d3-a456-426614174000";
    const REQUEST_BASE62: &str = "YQJpYwUwvbaLOwTUr4thA";
    let root = |name: &str| RootConfig {
        root_type: name.to_owned(),
        approval: ErasureApproval::Required,
        settle_delay_seconds: 0,
        tenant: false,
        tables: Vec::new(),
        reference_tables: Vec::new(),
        max_chunk_size: 0,
    };
    let store = Arc::new(MemStore::default());
    let executor = ErasureExecutor::new(store, vec![root("Workspace"), root("Person")]);
    let (workspaces, people) = (
        Operations::new(&executor, "Workspace"),
        Operations::new(&executor, "Person"),
    );

    let none: [String; 0] = [];
    let actor = Principal::new(REQUEST_BASE62, none.clone());
    let input = json!({"requestId": REQUEST, "rootId": REQUEST_BASE62});
    let submitted: Value = workspaces.submit(Some(&actor), &input).await.unwrap();
    for field in ["id", "rootId", "requestedBy"] {
        assert_eq!(submitted[field], REQUEST_BASE62, "{submitted}");
    }
    assert!(submitted["createdAt"].as_str().unwrap().ends_with('Z'));
    assert!(submitted.get("leaseHolder").is_none());
    for id in [REQUEST, REQUEST_BASE62] {
        let status: Value = workspaces.status(&id).await.unwrap();
        assert_eq!(status["stage"], "submitted");
    }
    let service = Principal::new("a-service", none);
    let other = json!({"requestId": uuid::Uuid::new_v4(), "rootId": REQUEST});
    let other: Value = people.submit(Some(&service), &other).await.unwrap();
    assert_eq!(other["requestedBy"], Value::Null);

    let digest = json!({"inventoryDigest": "digest"});
    let answers: [Result<Value, ApiError>; 6] = [
        people.status(&REQUEST).await,
        people.inventory(&REQUEST).await,
        people.approve(Some(&actor), &REQUEST, &digest).await,
        people.abort(&REQUEST).await,
        people.drain(&REQUEST).await,
        workspaces.status(&"no uuid").await,
    ];
    for answer in answers {
        assert_eq!(answer.unwrap_err().code, "not_found");
    }
    for input in [
        json!({"requestId": "", "rootId": REQUEST}),
        json!({"requestId": REQUEST, "rootId": "no uuid"}),
        json!({"requestId": REQUEST, "rootId": REQUEST, "mediatingActor": "no uuid"}),
    ] {
        let refused: Result<Value, ApiError> = workspaces.submit(None, &input).await;
        assert_eq!(refused.unwrap_err().code, "bad_request", "{input}");
    }
    let drained: Value = workspaces.drain(&REQUEST).await.unwrap();
    assert_eq!(drained["stage"], "inventoried");
    let inventory: Value = workspaces.inventory(&REQUEST).await.unwrap();
    assert_eq!(inventory["requestId"], REQUEST_BASE62);
    assert_eq!(inventory["inventoryDigest"], drained["inventoryDigest"]);
}

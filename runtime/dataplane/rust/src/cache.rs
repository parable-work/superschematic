//! Bounded per-engine caches for executable modules.

use std::collections::HashMap;
use std::sync::{Arc, Mutex, OnceLock};

use crate::{DataplaneError, SchemaHash};

// Each entry owns executable memory. Hits touch one entry. Only a miss
// with a full cache scans this small set to find the least recent use.
const CAPACITY: usize = 128;

type Cell<T> = Arc<OnceLock<Result<Arc<T>, DataplaneError>>>;

struct Entries<T> {
    modules: HashMap<SchemaHash, (u64, Cell<T>)>,
    clock: u64,
}

pub(crate) struct ModuleCache<T>(Mutex<Entries<T>>);

impl<T> ModuleCache<T> {
    pub(crate) fn new() -> Self {
        Self(Mutex::new(Entries {
            modules: HashMap::new(),
            clock: 0,
        }))
    }

    pub(crate) fn get_or_compile(
        &self,
        hash: SchemaHash,
        compile: impl FnOnce() -> Result<T, DataplaneError>,
    ) -> Result<Arc<T>, DataplaneError> {
        let cell = {
            let mut entries = self.0.lock().unwrap();
            entries.clock += 1;
            let now = entries.clock;
            if let Some((last_used, cell)) = entries.modules.get_mut(&hash) {
                *last_used = now;
                Arc::clone(cell)
            } else {
                if entries.modules.len() == CAPACITY {
                    let oldest = *entries
                        .modules
                        .iter()
                        .min_by_key(|(_, (last_used, _))| *last_used)
                        .unwrap()
                        .0;
                    entries.modules.remove(&oldest);
                }
                let cell = Arc::new(OnceLock::new());
                entries.modules.insert(hash, (now, Arc::clone(&cell)));
                cell
            }
        };
        // Concurrent misses for the same key share a compilation. No global
        // cache lock is held during compilation or while waiting for it.
        let result = cell.get_or_init(|| compile().map(Arc::new));
        if result.is_err() {
            // Allow a retry without removing a newer entry after eviction.
            let mut entries = self.0.lock().unwrap();
            if entries
                .modules
                .get(&hash)
                .is_some_and(|(_, current)| Arc::ptr_eq(current, &cell))
            {
                entries.modules.remove(&hash);
            }
        }
        result.clone()
    }

    pub(crate) fn len(&self) -> usize {
        self.0.lock().unwrap().modules.len()
    }

    pub(crate) fn clear(&self) {
        self.0.lock().unwrap().modules.clear();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hits_refresh_recency_and_eviction_does_not_invalidate_live_handles() {
        let cache = ModuleCache::new();
        let compile = |id| {
            cache
                .get_or_compile(SchemaHash([id; 32]), || Ok(id))
                .unwrap()
        };
        let first = compile(0);
        let second = compile(1);
        for i in 2..CAPACITY {
            compile(i as u8);
        }
        assert!(Arc::ptr_eq(&first, &compile(0)));
        compile(CAPACITY as u8);
        assert_eq!(cache.len(), CAPACITY);
        assert!(Arc::ptr_eq(&first, &compile(0)));
        assert!(!Arc::ptr_eq(&second, &compile(1)));
        assert_eq!(*second, 1);
    }

    #[test]
    fn failed_compilation_can_be_retried() {
        let cache = ModuleCache::new();
        let key = SchemaHash([0; 32]);
        assert!(cache
            .get_or_compile(key, || Err(DataplaneError::Codegen("failed".into())))
            .is_err());
        assert_eq!(cache.len(), 0);
        assert_eq!(*cache.get_or_compile(key, || Ok(123)).unwrap(), 123);
    }

    #[test]
    fn concurrent_misses_share_one_compilation() {
        use std::sync::atomic::{AtomicUsize, Ordering};
        let cache = ModuleCache::new();
        let attempts = AtomicUsize::new(0);
        let start = std::sync::Barrier::new(8);
        std::thread::scope(|scope| {
            for _ in 0..8 {
                scope.spawn(|| {
                    start.wait();
                    let value = cache
                        .get_or_compile(SchemaHash([1; 32]), || {
                            Ok(attempts.fetch_add(1, Ordering::Relaxed))
                        })
                        .unwrap();
                    assert_eq!(*value, 0);
                });
            }
        });
        assert_eq!(attempts.load(Ordering::Relaxed), 1);
    }
}

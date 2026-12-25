//! Cache state, LRU/TTL maintenance and the public `Cache` handle.

use super::backend;
use super::format::*;
use crate::protocol::{CacheStats, ThumbFormat};
use crate::source::SourceIdentity;
use std::collections::{HashMap, HashSet};
use std::path::PathBuf;
use std::time::{Duration, SystemTime};

/// Upper bound on entries examined by one periodic maintenance pass. Opening
/// the cache always scans the complete entries directory so the reported
/// inventory never truncates at an arbitrary 8192-entry ceiling.
const MAINTENANCE_SCAN_LIMIT: usize = 2048;

struct CacheInner {
    backend: Option<backend::Backend>,
    max_bytes: u64,
    ttl_secs: u64,
    inventory: HashMap<[u8; 32], EntryMeta>,
    used_bytes: u64,
    hits: u64,
    misses: u64,
    evictions: u64,
    writes: u64,
    errors: u64,
    clock: Clock,
    ops_since_maint: u64,
    last_maint: SystemTime,
    scan_cursor: usize,
}

impl CacheInner {
    fn enabled(&self) -> bool {
        self.backend.is_some() && self.max_bytes > 0 && self.ttl_secs > 0
    }

    fn safe(&self) -> bool {
        self.backend.is_some()
    }

    fn inventory_remove(&mut self, key: &[u8; 32]) {
        if let Some(old) = self.inventory.remove(key) {
            self.used_bytes = self.used_bytes.saturating_sub(old.size);
        }
    }

    fn inventory_put(&mut self, key: [u8; 32], meta: EntryMeta) {
        self.inventory_remove(&key);
        self.used_bytes = self.used_bytes.saturating_add(meta.size);
        self.inventory.insert(key, meta);
    }

    fn disable_unsafe(&mut self) {
        self.backend = None;
        self.inventory.clear();
        self.used_bytes = 0;
    }

    /// Re-scan only the helper's own entries directory. `max_entries == None`
    /// scans every name (startup reconcile); `Some(limit)` performs a rotated
    /// bounded maintenance pass that preserves metadata for unscanned entries.
    /// Invalid, unsafe and expired entries are unlinked without following
    /// symlinks; transient I/O errors never unlink a valid entry.
    fn reconcile(&mut self, now: SystemTime, max_entries: Option<usize>, full_checks: &mut usize) {
        let Some(backend) = self.backend.as_ref() else {
            return;
        };
        if !backend.verify_live() {
            self.disable_unsafe();
            self.errors = self.errors.saturating_add(1);
            return;
        }
        let names = match backend.list_cache_names() {
            Ok(names) => names,
            Err(_) => {
                self.errors = self.errors.saturating_add(1);
                return;
            }
        };
        let now_secs = unix_secs(now);
        let mut new_inventory = HashMap::with_capacity(self.inventory.len());
        let mut new_used = 0u64;
        let total_names = names.len();
        let bounded = max_entries.is_some();
        let start = if !bounded || total_names == 0 {
            0
        } else {
            self.scan_cursor % total_names
        };
        let to_process = match max_entries {
            Some(limit) => limit.min(total_names),
            None => total_names,
        };
        let mut processed_keys: HashSet<[u8; 32]> = HashSet::new();
        let old_inventory = &self.inventory;
        for offset in 0..to_process {
            let name = &names[(start + offset) % total_names];
            if is_temp_name(name) {
                continue;
            }
            let Some(key) = parse_entry_name(name) else {
                continue;
            };
            processed_keys.insert(key);
            let mut header_result: Option<(CacheHeader, u64, SystemTime)> = None;
            let mut remove_reason = false;
            let mut preserve_old = false;
            if *full_checks > 0 {
                *full_checks -= 1;
                match backend.read_exact_entry(name, false) {
                    Ok(read) => match validate_full(&read.data, Some(&key), None) {
                        Ok((header, _)) => {
                            header_result = Some((header, read.full_size, read.mtime))
                        }
                        Err(_) => remove_reason = true,
                    },
                    Err(EntryReadError::Missing) => {}
                    Err(EntryReadError::Invalid) | Err(EntryReadError::Unsafe) => {
                        remove_reason = true
                    }
                    Err(EntryReadError::Io) => {
                        // Transient resource error: keep the previous metadata
                        // and never delete a possibly valid entry.
                        self.errors = self.errors.saturating_add(1);
                        preserve_old = old_inventory.contains_key(&key);
                    }
                }
            } else if let Some(old) = old_inventory.get(&key) {
                match backend.stat_existing(name) {
                    EntryStat::Ok { size, mtime } => {
                        header_result = Some((
                            CacheHeader {
                                format: ThumbFormat::Jpeg,
                                width: 1,
                                height: 1,
                                total_len: 1,
                                created_unix_secs: old.created_unix_secs,
                                identity: SourceIdentity {
                                    dev: 0,
                                    ino: 0,
                                    size: 0,
                                    mtime_ns: 0,
                                    ctime_ns: 0,
                                },
                                key_digest: key,
                                payload_sha256: [0; 32],
                            },
                            size,
                            mtime,
                        ));
                    }
                    EntryStat::Missing => {}
                    EntryStat::Unsafe => {
                        remove_reason = true;
                    }
                    EntryStat::Io => {
                        self.errors = self.errors.saturating_add(1);
                        preserve_old = true;
                    }
                }
            } else {
                match backend.read_exact_entry(name, true) {
                    Ok(read) => match validate_basic_header(&read.data, &key) {
                        Ok(header)
                            if read.full_size
                                == CACHE_HEADER_LEN as u64 + header.total_len as u64 =>
                        {
                            header_result = Some((header, read.full_size, read.mtime));
                        }
                        _ => remove_reason = true,
                    },
                    Err(EntryReadError::Missing) => {}
                    Err(EntryReadError::Invalid) | Err(EntryReadError::Unsafe) => {
                        remove_reason = true
                    }
                    Err(EntryReadError::Io) => {
                        self.errors = self.errors.saturating_add(1);
                    }
                }
            }
            if remove_reason {
                let _ = backend.remove(name);
                self.errors = self.errors.saturating_add(1);
                continue;
            }
            if preserve_old {
                if let Some(old) = old_inventory.get(&key) {
                    new_used = new_used.saturating_add(old.size);
                    new_inventory.insert(key, *old);
                }
                continue;
            }
            let Some((header, size, mtime)) = header_result else {
                continue;
            };
            let expired = now_secs.saturating_sub(header.created_unix_secs) >= self.ttl_secs;
            if expired {
                if backend.remove(name).is_ok() {
                    self.evictions = self.evictions.saturating_add(1);
                } else {
                    self.errors = self.errors.saturating_add(1);
                }
                continue;
            }
            new_used = new_used.saturating_add(size);
            new_inventory.insert(
                key,
                EntryMeta {
                    size,
                    mtime,
                    created_unix_secs: header.created_unix_secs,
                },
            );
        }
        // Unscanned entries keep their previous inventory metadata so a
        // bounded maintenance pass never makes stats or used_bytes drop
        // entries that a later rotated pass will examine.
        if bounded {
            for offset in to_process..total_names {
                let name = &names[(start + offset) % total_names];
                if is_temp_name(name) {
                    continue;
                }
                let Some(key) = parse_entry_name(name) else {
                    continue;
                };
                if processed_keys.contains(&key) {
                    continue;
                }
                if let Some(old) = old_inventory.get(&key) {
                    new_used = new_used.saturating_add(old.size);
                    new_inventory.insert(key, *old);
                }
            }
        }
        self.inventory = new_inventory;
        self.used_bytes = new_used;
        self.scan_cursor = if !bounded || total_names == 0 {
            0
        } else {
            (start + to_process) % total_names
        };
        let _ = backend.cleanup_stale_temps_from(&names, now);
    }

    fn evict_to_budget(&mut self) {
        if self.used_bytes <= self.max_bytes {
            return;
        }
        let Some(backend) = self.backend.as_ref() else {
            return;
        };
        let mut victims: Vec<(SystemTime, [u8; 32], u64)> = self
            .inventory
            .iter()
            .map(|(key, meta)| (meta.mtime, *key, meta.size))
            .collect();
        victims.sort_unstable_by(|a, b| a.0.cmp(&b.0).then_with(|| a.1.cmp(&b.1)));
        for (_, key, size) in victims {
            if self.used_bytes <= self.max_bytes {
                break;
            }
            let name = key_to_name(&key);
            if backend.remove(&name).is_ok() {
                self.inventory.remove(&key);
                self.used_bytes = self.used_bytes.saturating_sub(size);
                self.evictions = self.evictions.saturating_add(1);
            } else {
                self.inventory.remove(&key);
                self.used_bytes = self.used_bytes.saturating_sub(size);
                self.errors = self.errors.saturating_add(1);
            }
        }
        if self.inventory.is_empty() {
            self.used_bytes = 0;
        }
    }

    fn lookup(&mut self, key: &[u8; 32], identity: &SourceIdentity) -> Option<CachedThumbnail> {
        if !self.enabled() {
            self.misses = self.misses.saturating_add(1);
            return None;
        }
        {
            let backend = self.backend.as_ref().unwrap();
            if !backend.verify_live() {
                self.disable_unsafe();
                self.errors = self.errors.saturating_add(1);
                self.misses = self.misses.saturating_add(1);
                return None;
            }
        }
        let now = self.clock.now();
        let now_secs = unix_secs(now);
        let name = key_to_name(key);
        let read = match self
            .backend
            .as_ref()
            .unwrap()
            .read_exact_entry(&name, false)
        {
            Ok(read) => read,
            Err(EntryReadError::Missing) => {
                self.inventory_remove(key);
                self.misses = self.misses.saturating_add(1);
                self.ops_since_maint = self.ops_since_maint.saturating_add(1);
                return None;
            }
            Err(EntryReadError::Io) => {
                // Transient open/read error (EMFILE, ENOMEM, EIO, ...): treat
                // as a miss but never unlink the cache entry.
                self.errors = self.errors.saturating_add(1);
                self.misses = self.misses.saturating_add(1);
                self.ops_since_maint = self.ops_since_maint.saturating_add(1);
                return None;
            }
            Err(_) => {
                let _ = self.backend.as_ref().unwrap().remove(&name);
                self.inventory_remove(key);
                self.errors = self.errors.saturating_add(1);
                self.misses = self.misses.saturating_add(1);
                self.ops_since_maint = self.ops_since_maint.saturating_add(1);
                return None;
            }
        };
        let (header, _payload) = match validate_full(&read.data, Some(key), Some(identity)) {
            Ok(parsed) => parsed,
            Err(_) => {
                let _ = self.backend.as_ref().unwrap().remove(&name);
                self.inventory_remove(key);
                self.errors = self.errors.saturating_add(1);
                self.misses = self.misses.saturating_add(1);
                self.ops_since_maint = self.ops_since_maint.saturating_add(1);
                return None;
            }
        };
        if read.full_size != read.data.len() as u64
            || read.data.len() != CACHE_HEADER_LEN + header.total_len as usize
        {
            let _ = self.backend.as_ref().unwrap().remove(&name);
            self.inventory_remove(key);
            self.errors = self.errors.saturating_add(1);
            self.misses = self.misses.saturating_add(1);
            self.ops_since_maint = self.ops_since_maint.saturating_add(1);
            return None;
        }
        if now_secs.saturating_sub(header.created_unix_secs) >= self.ttl_secs {
            let _ = self.backend.as_ref().unwrap().remove(&name);
            self.inventory_remove(key);
            self.evictions = self.evictions.saturating_add(1);
            self.misses = self.misses.saturating_add(1);
            self.ops_since_maint = self.ops_since_maint.saturating_add(1);
            return None;
        }
        let payload_len = header.total_len as usize;
        let full_size = read.full_size;
        let created_unix_secs = header.created_unix_secs;
        let format = header.format;
        let width = header.width;
        let height = header.height;
        let payload_sha256 = header.payload_sha256;
        // Refresh LRU time on the already-open, validated descriptor (Unix
        // futimens); the Windows test backend falls back to a writable handle.
        if self
            .backend
            .as_ref()
            .unwrap()
            .set_mtime(&name, &read, now)
            .is_err()
        {
            self.errors = self.errors.saturating_add(1);
        }
        // Drop the file handle and reuse the read buffer in place instead of
        // allocating a second Vec for the thumbnail payload.
        drop(read.file);
        let mut data = read.data;
        data.copy_within(CACHE_HEADER_LEN..CACHE_HEADER_LEN + payload_len, 0);
        data.truncate(payload_len);
        self.inventory_put(
            *key,
            EntryMeta {
                size: full_size,
                mtime: now,
                created_unix_secs,
            },
        );
        self.hits = self.hits.saturating_add(1);
        self.ops_since_maint = self.ops_since_maint.saturating_add(1);
        Some(CachedThumbnail {
            format,
            width,
            height,
            data,
            sha256: payload_sha256,
        })
    }

    #[allow(clippy::too_many_arguments)]
    fn store_with_digest(
        &mut self,
        key: &[u8; 32],
        identity: &SourceIdentity,
        format: ThumbFormat,
        width: u16,
        height: u16,
        payload: &[u8],
        payload_digest: Option<[u8; 32]>,
    ) -> bool {
        if !self.enabled() {
            return false;
        }
        let total_size = (CACHE_HEADER_LEN + payload.len()) as u64;
        if payload.is_empty()
            || payload.len() > crate::protocol::MAX_THUMB_BYTES
            || total_size > self.max_bytes
            || !matches!(format, ThumbFormat::Jpeg | ThumbFormat::Png)
            || width == 0
            || height == 0
            || width > crate::protocol::MAX_MAX_SIDE
            || height > crate::protocol::MAX_MAX_SIDE
        {
            return false;
        }
        {
            let backend = self.backend.as_ref().unwrap();
            if !backend.verify_live() {
                self.disable_unsafe();
                self.errors = self.errors.saturating_add(1);
                return false;
            }
        }
        let now = self.clock.now();
        let created = unix_secs(now);
        let bytes = match payload_digest {
            Some(digest) => {
                build_entry_with_digest(format, width, height, created, identity, key, payload, digest)
            }
            None => build_entry(format, width, height, created, identity, key, payload),
        };
        let name = key_to_name(key);
        if self
            .backend
            .as_ref()
            .unwrap()
            .write_atomic(&name, &bytes, now)
            .is_err()
        {
            self.errors = self.errors.saturating_add(1);
            return false;
        }
        self.writes = self.writes.saturating_add(1);
        self.inventory_put(
            *key,
            EntryMeta {
                size: bytes.len() as u64,
                mtime: now,
                created_unix_secs: created,
            },
        );
        // Keep the write path O(1) apart from budget eviction: cross-process
        // reconciliation and stale-temp cleanup run from the low-frequency
        // maintenance tick and at startup.
        self.evict_to_budget();
        self.ops_since_maint = self.ops_since_maint.saturating_add(1);
        true
    }

    fn stats(&self) -> CacheStats {
        CacheStats {
            used_bytes: self.used_bytes,
            max_bytes: self.max_bytes,
            entries: self.inventory.len() as u64,
            hits: self.hits,
            misses: self.misses,
            evictions: self.evictions,
            writes: self.writes,
            errors: self.errors,
            enabled: self.enabled(),
            safe: self.safe(),
        }
    }
}

pub struct Cache {
    inner: std::sync::Mutex<CacheInner>,
}

fn cache_base_from_env() -> Option<PathBuf> {
    if let Some(xdg) = std::env::var_os("XDG_CACHE_HOME") {
        let path = PathBuf::from(xdg);
        if !path.as_os_str().is_empty() && path.is_absolute() {
            return Some(path);
        }
    }
    if let Some(home) = std::env::var_os("HOME") {
        let path = PathBuf::from(home);
        if !path.as_os_str().is_empty() && path.is_absolute() {
            return Some(path.join(".cache"));
        }
    }
    None
}

impl Cache {
    pub fn from_env(config: CacheConfig) -> Self {
        match cache_base_from_env() {
            Some(base) => Self::open_at_with_clock(base, config, Clock::system()),
            None => Self::unavailable(config, Clock::system()),
        }
    }

    pub fn open_at(base: PathBuf, config: CacheConfig) -> Self {
        Self::open_at_with_clock(base, config, Clock::system())
    }

    pub(crate) fn open_at_with_clock(base: PathBuf, config: CacheConfig, clock: Clock) -> Self {
        // cache_ttl_secs == 0 disables the persistent cache completely: no
        // directory is opened, existing entries are not touched, and no
        // writes or maintenance happen.
        if config.ttl_secs == 0 {
            return Self::unavailable(config, clock);
        }
        let backend = backend::Backend::open(&base).ok();
        let now = clock.now();
        let mut inner = CacheInner {
            backend,
            max_bytes: config.max_bytes,
            ttl_secs: config.ttl_secs,
            inventory: HashMap::new(),
            used_bytes: 0,
            hits: 0,
            misses: 0,
            evictions: 0,
            writes: 0,
            errors: 0,
            clock,
            ops_since_maint: 0,
            last_maint: now,
            scan_cursor: 0,
        };
        if inner.backend.is_some() {
            let mut full_checks = FULL_VALIDATIONS_AT_OPEN;
            inner.reconcile(now, None, &mut full_checks);
            inner.evict_to_budget();
        }
        Self {
            inner: std::sync::Mutex::new(inner),
        }
    }

    fn unavailable(config: CacheConfig, clock: Clock) -> Self {
        let now = clock.now();
        Self {
            inner: std::sync::Mutex::new(CacheInner {
                backend: None,
                max_bytes: config.max_bytes,
                ttl_secs: config.ttl_secs,
                inventory: HashMap::new(),
                used_bytes: 0,
                hits: 0,
                misses: 0,
                evictions: 0,
                writes: 0,
                errors: 0,
                clock,
                ops_since_maint: 0,
                last_maint: now,
                scan_cursor: 0,
            }),
        }
    }

    pub fn lookup(&self, key: &[u8; 32], identity: &SourceIdentity) -> Option<CachedThumbnail> {
        self.inner
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .lookup(key, identity)
    }

    #[allow(clippy::too_many_arguments)]
    pub fn store(
        &self,
        key: &[u8; 32],
        identity: &SourceIdentity,
        format: ThumbFormat,
        width: u16,
        height: u16,
        payload: &[u8],
    ) -> bool {
        self.inner
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .store_with_digest(key, identity, format, width, height, payload, None)
    }

    #[allow(clippy::too_many_arguments)]
    pub fn store_with_digest(
        &self,
        key: &[u8; 32],
        identity: &SourceIdentity,
        format: ThumbFormat,
        width: u16,
        height: u16,
        payload: &[u8],
        payload_digest: [u8; 32],
    ) -> bool {
        self.inner
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .store_with_digest(
                key,
                identity,
                format,
                width,
                height,
                payload,
                Some(payload_digest),
            )
    }

    pub fn stats(&self) -> CacheStats {
        self.inner.lock().unwrap_or_else(|e| e.into_inner()).stats()
    }

    pub fn clear(&self) -> (u64, u64) {
        let mut inner = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        let Some(backend) = inner.backend.as_ref() else {
            return (0, 0);
        };
        if !backend.verify_live() {
            inner.disable_unsafe();
            inner.errors = inner.errors.saturating_add(1);
            return (0, 0);
        }
        match backend.clear_names() {
            Ok(result) => {
                if result.failed == 0 {
                    inner.inventory.clear();
                    inner.used_bytes = 0;
                } else {
                    for key in &result.removed_keys {
                        inner.inventory_remove(key);
                    }
                }
                inner.errors = inner.errors.saturating_add(result.failed);
                inner.ops_since_maint = 0;
                (result.removed_bytes, result.removed_entries)
            }
            Err(_) => {
                inner.errors = inner.errors.saturating_add(1);
                (0, 0)
            }
        }
    }

    /// Remove one entry by key (used only when a post-store source identity
    /// check detects that the source changed in the final write window).
    pub fn invalidate(&self, key: &[u8; 32]) {
        let mut inner = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        let Some(backend) = inner.backend.as_ref() else {
            return;
        };
        if !backend.verify_live() {
            inner.disable_unsafe();
            inner.errors = inner.errors.saturating_add(1);
            return;
        }
        let name = key_to_name(key);
        if backend.remove(&name).is_ok() {
            inner.inventory_remove(key);
        } else {
            inner.errors = inner.errors.saturating_add(1);
        }
    }

    /// Bounded long-session maintenance. Called periodically by the event loop;
    /// it only touches the helper-owned entries directory.
    pub fn maintenance_tick(&self) {
        let mut inner = self.inner.lock().unwrap_or_else(|e| e.into_inner());
        if inner.backend.is_none() {
            return;
        }
        let now = inner.clock.now();
        let elapsed = now
            .duration_since(inner.last_maint)
            .unwrap_or(Duration::ZERO);
        if inner.ops_since_maint < 64 && elapsed < Duration::from_secs(60) {
            return;
        }
        inner.ops_since_maint = 0;
        inner.last_maint = now;
        let mut full_checks = 8usize;
        inner.reconcile(now, Some(MAINTENANCE_SCAN_LIMIT), &mut full_checks);
        inner.evict_to_budget();
    }
}

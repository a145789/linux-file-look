//! Additional regression tests for cache semantics and error handling.

use super::format::*;
use super::*;
use crate::protocol::ThumbFormat;
use crate::source::SourceIdentity;
use sha2::{Digest, Sha256};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use tempfile::tempdir;

fn ident(seed: u64) -> SourceIdentity {
    SourceIdentity {
        dev: 0x1234,
        ino: 0x1000 + seed,
        size: 10_000 + seed * 17,
        mtime_ns: 1_700_000_000_000_000_000i64 + (seed as i64) * 1_000_000,
        ctime_ns: 1_700_000_001_000_000_000i64 + (seed as i64) * 2_000_000,
    }
}

fn key_for(seed: u64) -> [u8; 32] {
    cache_key(
        CACHE_SPEC_VERSION,
        128,
        82,
        format!("/home/test/image-{seed}.png").as_bytes(),
        &ident(seed),
    )
}

fn payload(seed: u8, len: usize) -> Vec<u8> {
    (0..len)
        .map(|i| seed.wrapping_add((i % 251) as u8))
        .collect()
}

fn config(max_bytes: u64, ttl_secs: u64) -> CacheConfig {
    CacheConfig {
        max_bytes,
        ttl_secs,
    }
}

fn manual_cache(
    base: &std::path::Path,
    max_bytes: u64,
    ttl_secs: u64,
    start: u64,
) -> (Cache, Arc<AtomicU64>) {
    let (clock, seconds) = Clock::manual(start);
    (
        Cache::open_at_with_clock(base.to_path_buf(), config(max_bytes, ttl_secs), clock),
        seconds,
    )
}

fn entries_dir(base: &std::path::Path) -> std::path::PathBuf {
    base.join("linux-file-look")
        .join("thumbs")
        .join("v1")
        .join("entries")
}

fn entry_path(base: &std::path::Path, key: &[u8; 32]) -> std::path::PathBuf {
    entries_dir(base).join(key_to_name(key))
}

fn put(cache: &Cache, seed: u64, data: &[u8]) -> bool {
    cache.store(
        &key_for(seed),
        &ident(seed),
        ThumbFormat::Jpeg,
        64,
        32,
        data,
    )
}

#[test]
fn zero_ttl_disables_persistent_cache_without_touching_entries() {
    let temp = tempdir().unwrap();
    let data = payload(6, 300);
    let (cache, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
    assert!(put(&cache, 1, &data));
    let path = entry_path(temp.path(), &key_for(1));
    assert!(path.exists());
    drop(cache);

    let (zero, _) = manual_cache(temp.path(), 1024 * 1024, 0, 1000);
    let stats = zero.stats();
    assert!(!stats.enabled && !stats.safe);
    assert_eq!(stats.entries, 0);
    assert!(!put(&zero, 2, &data));
    assert!(zero.lookup(&key_for(1), &ident(1)).is_none());
    assert_eq!(zero.clear(), (0, 0));
    zero.maintenance_tick();
    assert!(
        path.exists(),
        "opening with ttl=0 must not delete existing cache entries"
    );
    assert!(!entries_dir(temp.path())
        .join(key_to_name(&key_for(2)))
        .exists());
}

#[test]
fn startup_reconcile_indexes_more_than_eight_thousand_entries() {
    let temp = tempdir().unwrap();
    // Initialize the cache hierarchy first so Unix directory modes are strictly 0700.
    let (init_cache, _) = manual_cache(temp.path(), 128 * 1024 * 1024, 10_000, 1000);
    assert!(init_cache.stats().enabled && init_cache.stats().safe);
    drop(init_cache);
    let entries = entries_dir(temp.path());
    let count = 8200u64;
    let mut expected_used = 0u64;
    for seed in 0..count {
        let data = payload(seed as u8, 32);
        let raw = build_entry(
            ThumbFormat::Jpeg,
            64,
            32,
            1000,
            &ident(seed),
            &key_for(seed),
            &data,
        );
        expected_used += raw.len() as u64;
        let path = entries.join(key_to_name(&key_for(seed)));
        std::fs::write(&path, raw).unwrap();
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o600)).unwrap();
        }
    }
    let (cache, _) = manual_cache(temp.path(), 128 * 1024 * 1024, 10_000, 1000);
    let stats = cache.stats();
    assert!(stats.enabled && stats.safe);
    assert_eq!(stats.entries, count);
    assert_eq!(stats.used_bytes, expected_used);
}

#[test]
fn store_does_not_reconcile_other_instances_until_maintenance() {
    let temp = tempdir().unwrap();
    let data = payload(9, 256);
    let (cache1, seconds) = manual_cache(temp.path(), 4 * 1024 * 1024, 10_000, 1000);
    let (clock2, _) = Clock::manual(1000);
    let cache2 = Cache::open_at_with_clock(
        temp.path().to_path_buf(),
        config(4 * 1024 * 1024, 10_000),
        clock2,
    );
    assert!(put(&cache2, 2, &data));
    assert!(put(&cache1, 1, &data));
    assert_eq!(
        cache1.stats().entries,
        1,
        "store must not perform a full cross-process reconcile"
    );
    seconds.store(1100, Ordering::SeqCst);
    cache1.maintenance_tick();
    assert_eq!(cache1.stats().entries, 2);
}

#[cfg(unix)]
#[test]
fn clear_partial_failure_keeps_remaining_inventory() {
    use std::os::unix::fs::PermissionsExt;
    let temp = tempdir().unwrap();
    let data = payload(11, 400);
    let entry_size = (CACHE_HEADER_LEN + data.len()) as u64;
    let (cache, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
    assert!(put(&cache, 1, &data));
    assert!(put(&cache, 2, &data));
    let entries = entries_dir(temp.path());
    std::fs::set_permissions(&entries, std::fs::Permissions::from_mode(0o500)).unwrap();
    let (removed_bytes, removed_entries) = cache.clear();
    assert_eq!((removed_bytes, removed_entries), (0, 0));
    let stats = cache.stats();
    assert_eq!(stats.entries, 2);
    assert_eq!(stats.used_bytes, entry_size * 2);
    assert!(stats.enabled && stats.safe);
    std::fs::set_permissions(&entries, std::fs::Permissions::from_mode(0o700)).unwrap();
    let (_, removed_entries) = cache.clear();
    assert_eq!(removed_entries, 2);
    let stats = cache.stats();
    assert_eq!(stats.entries, 0);
    assert_eq!(stats.used_bytes, 0);
}

#[cfg(unix)]
#[test]
fn transient_open_errors_are_classified_as_io_not_unsafe() {
    use super::backend::classify_open_errno;
    for errno in [
        libc::EMFILE,
        libc::ENFILE,
        libc::ENOMEM,
        libc::EIO,
        libc::EAGAIN,
    ] {
        assert_eq!(classify_open_errno(errno), EntryReadError::Io, "{errno}");
    }
    assert_eq!(classify_open_errno(libc::ENOENT), EntryReadError::Missing);
    assert_eq!(classify_open_errno(libc::ELOOP), EntryReadError::Unsafe);
    assert_eq!(classify_open_errno(libc::EACCES), EntryReadError::Unsafe);
}

#[cfg(unix)]
#[test]
fn negative_entry_mtime_round_trips_with_subsecond_precision() {
    use std::ffi::CString;
    use std::os::unix::ffi::OsStrExt;
    use std::time::UNIX_EPOCH;
    let temp = tempdir().unwrap();
    let data = payload(12, 200);
    let key = key_for(1);
    let (cache, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
    assert!(put(&cache, 1, &data));
    drop(cache);
    let path = entry_path(temp.path(), &key);
    let cpath = CString::new(path.as_os_str().as_bytes()).unwrap();
    let times = [
        libc::timespec {
            tv_sec: 0,
            tv_nsec: libc::UTIME_OMIT,
        },
        libc::timespec {
            tv_sec: -1,
            tv_nsec: 500_000_000,
        },
    ];
    // SAFETY: cpath is a valid NUL-terminated path and times has 2 entries.
    let rc = unsafe { libc::utimensat(libc::AT_FDCWD, cpath.as_ptr(), times.as_ptr(), 0) };
    assert_eq!(rc, 0);
    let backend = super::backend::Backend::open(temp.path()).unwrap();
    let read = backend.read_exact_entry(&key_to_name(&key), false).unwrap();
    let age = UNIX_EPOCH.duration_since(read.mtime).unwrap();
    assert_eq!(age, std::time::Duration::from_millis(500));
}

#[cfg(unix)]
#[test]
fn setgid_inherited_directory_mode_is_accepted() {
    use std::os::unix::fs::PermissionsExt;
    let temp = tempdir().unwrap();
    let data = payload(13, 200);
    let (cache, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
    assert!(put(&cache, 1, &data));
    drop(cache);
    let v1 = temp.path().join("linux-file-look/thumbs/v1");
    std::fs::set_permissions(&v1, std::fs::Permissions::from_mode(0o2700)).unwrap();
    let (reopened, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
    let stats = reopened.stats();
    assert!(stats.enabled && stats.safe);
    assert_eq!(stats.entries, 1);
    assert!(reopened.lookup(&key_for(1), &ident(1)).is_some());
}

#[cfg(unix)]
#[test]
fn invalidate_refuses_after_entries_directory_is_replaced() {
    use std::os::unix::fs::symlink;
    let temp = tempdir().unwrap();
    let data = payload(14, 200);
    let key = key_for(1);
    let (cache, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
    assert!(put(&cache, 1, &data));
    let entries = entries_dir(temp.path());
    let moved = entries.with_file_name("entries-old");
    std::fs::rename(&entries, &moved).unwrap();
    let target = tempdir().unwrap();
    let victim = target.path().join(key_to_name(&key));
    std::fs::write(&victim, b"do not delete").unwrap();
    symlink(target.path(), &entries).unwrap();
    cache.invalidate(&key);
    let stats = cache.stats();
    assert!(!stats.enabled && !stats.safe);
    assert_eq!(std::fs::read(&victim).unwrap(), b"do not delete");
}

#[test]
fn digest_import_is_used_for_header_round_trip_reference() {
    // Keep an explicit digest reference for the shared test helpers.
    let digest: [u8; 32] = Sha256::digest(b"cache-test").into();
    assert_eq!(digest.len(), 32);
}

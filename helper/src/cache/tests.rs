use super::*;
use super::format::*;
use crate::source::SourceIdentity;
use crate::protocol::ThumbFormat;
use crc32fast::Hasher as Crc32;
use std::time::UNIX_EPOCH;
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
    fn cache_key_is_deterministic_and_domain_separated() {
        let identity = ident(1);
        let path = b"/home/test/image.png";
        let base = cache_key(CACHE_SPEC_VERSION, 128, 82, path, &identity);
        assert_eq!(
            base,
            cache_key(CACHE_SPEC_VERSION, 128, 82, path, &identity)
        );

        // Independent re-computation of the documented byte serialization.
        let mut independent = Sha256::new();
        independent.update((CACHE_KEY_DOMAIN.len() as u32).to_le_bytes());
        independent.update(CACHE_KEY_DOMAIN);
        independent.update(CACHE_SPEC_VERSION.to_le_bytes());
        independent.update(128u16.to_le_bytes());
        independent.update([82u8]);
        independent.update((path.len() as u32).to_le_bytes());
        independent.update(path);
        independent.update(identity.dev.to_le_bytes());
        independent.update(identity.ino.to_le_bytes());
        independent.update(identity.size.to_le_bytes());
        independent.update(identity.mtime_ns.to_le_bytes());
        independent.update(identity.ctime_ns.to_le_bytes());
        let independent: [u8; 32] = independent.finalize().into();
        assert_eq!(base, independent);

        assert_ne!(base, cache_key(2, 128, 82, path, &identity));
        assert_ne!(
            base,
            cache_key(CACHE_SPEC_VERSION, 127, 82, path, &identity)
        );
        assert_ne!(
            base,
            cache_key(CACHE_SPEC_VERSION, 128, 81, path, &identity)
        );
        assert_ne!(
            base,
            cache_key(
                CACHE_SPEC_VERSION,
                128,
                82,
                b"/home/test/other.png",
                &identity
            )
        );
        for mutate in 0..5 {
            let mut changed = identity;
            match mutate {
                0 => changed.dev += 1,
                1 => changed.ino += 1,
                2 => changed.size += 1,
                3 => changed.mtime_ns += 1,
                _ => changed.ctime_ns += 1,
            }
            assert_ne!(base, cache_key(CACHE_SPEC_VERSION, 128, 82, path, &changed));
        }
    }

    #[test]
    fn binary_header_and_crc_layout_round_trip() {
        let key = key_for(9);
        let identity = ident(9);
        let data = payload(0x42, 321);
        let raw = build_entry(
            ThumbFormat::Png,
            96,
            48,
            1_701_234_567,
            &identity,
            &key,
            &data,
        );
        assert_eq!(raw.len(), CACHE_HEADER_LEN + data.len());
        assert_eq!(raw.len(), 160 + 321);
        assert_eq!(&raw[0..8], &CACHE_HEADER_MAGIC);
        assert_eq!(read_u16(&raw, 8), CACHE_ENTRY_VERSION);
        assert_eq!(read_u16(&raw, 10), 160);
        assert_eq!(read_u16(&raw, 12), CACHE_SPEC_VERSION);
        assert_eq!(raw[14], ThumbFormat::Png as u8);
        assert_eq!(read_u16(&raw, 16), 96);
        assert_eq!(read_u16(&raw, 18), 48);
        assert_eq!(read_u32(&raw, 20), 321);
        assert_eq!(read_u64(&raw, 24), 1_701_234_567);
        assert_eq!(read_u64(&raw, 32), identity.dev);
        assert_eq!(read_u64(&raw, 40), identity.ino);
        assert_eq!(read_u64(&raw, 48), identity.size);
        assert_eq!(read_i64(&raw, 56), identity.mtime_ns);
        assert_eq!(read_i64(&raw, 64), identity.ctime_ns);
        assert_eq!(&raw[72..104], &key);
        assert_eq!(&raw[104..136], &Sha256::digest(&data)[..]);
        let mut crc = Crc32::new();
        crc.update(&raw[..156]);
        crc.update(&data);
        assert_eq!(read_u32(&raw, 156), crc.finalize());

        let (header, body) = validate_full(&raw, Some(&key), Some(&identity)).unwrap();
        assert_eq!(header.format, ThumbFormat::Png);
        assert_eq!((header.width, header.height), (96, 48));
        assert_eq!(header.created_unix_secs, 1_701_234_567);
        assert_eq!(body, &data[..]);
        assert!(validate_full(&raw, Some(&key_for(10)), Some(&identity)).is_err());
        assert!(validate_full(&raw, Some(&key), Some(&ident(10))).is_err());
        assert!(validate_basic_header(&raw[..CACHE_HEADER_LEN], &key).is_ok());
        assert!(validate_basic_header(&raw[..CACHE_HEADER_LEN], &key_for(10)).is_err());

        let mut bad_payload_crc = raw.clone();
        bad_payload_crc[160 + 7] ^= 1;
        assert!(validate_full(&bad_payload_crc, Some(&key), Some(&identity)).is_err());

        let mut bad_header_crc = raw.clone();
        bad_header_crc[16] ^= 1;
        assert!(validate_full(&bad_header_crc, Some(&key), Some(&identity)).is_err());

        let mut bad_version = raw.clone();
        bad_version[8..10].copy_from_slice(&2u16.to_le_bytes());
        assert!(validate_full(&bad_version, Some(&key), Some(&identity)).is_err());

        let mut bad_format = raw.clone();
        bad_format[14] = ThumbFormat::None as u8;
        assert!(validate_full(&bad_format, Some(&key), Some(&identity)).is_err());

        let mut bad_width = raw.clone();
        bad_width[16..18].copy_from_slice(&129u16.to_le_bytes());
        assert!(validate_full(&bad_width, Some(&key), Some(&identity)).is_err());

        let mut bad_reserved = raw.clone();
        bad_reserved[140] = 1;
        assert!(validate_full(&bad_reserved, Some(&key), Some(&identity)).is_err());

        let mut trailing = raw.clone();
        trailing.push(0);
        assert!(validate_full(&trailing, Some(&key), Some(&identity)).is_err());
        assert!(validate_full(&raw[..raw.len() - 1], Some(&key), Some(&identity)).is_err());
        assert!(validate_full(&raw[..100], Some(&key), Some(&identity)).is_err());
    }

    #[test]
    fn store_lookup_reopen_and_permissions() {
        let temp = tempdir().unwrap();
        let (cache, seconds) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
        let data = payload(7, 2000);
        let key = key_for(1);
        assert!(cache.lookup(&key, &ident(1)).is_none());
        assert!(put(&cache, 1, &data));
        let stats = cache.stats();
        assert!(stats.enabled && stats.safe);
        assert_eq!(stats.writes, 1);
        assert_eq!(stats.entries, 1);
        assert_eq!(stats.misses, 1);
        assert_eq!(stats.used_bytes, (CACHE_HEADER_LEN + data.len()) as u64);
        assert_eq!(stats.max_bytes, 1024 * 1024);

        seconds.store(1500, Ordering::SeqCst);
        let hit = cache.lookup(&key, &ident(1)).unwrap();
        assert_eq!(hit.format, ThumbFormat::Jpeg);
        assert_eq!((hit.width, hit.height), (64, 32));
        assert_eq!(hit.data, data);
        assert_eq!(hit.sha256, <[u8; 32]>::from(Sha256::digest(&data)));
        let stats = cache.stats();
        assert_eq!(stats.hits, 1);
        assert_eq!(stats.misses, 1);
        let path = entry_path(temp.path(), &key);
        let mtime = std::fs::metadata(&path)
            .unwrap()
            .modified()
            .unwrap()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_secs();
        assert_eq!(mtime, 1500, "cache hit must refresh mtime for LRU");

        #[cfg(unix)]
        {
            use std::os::unix::fs::{MetadataExt, PermissionsExt};
            let euid = unsafe { libc::geteuid() };
            let mut dir = temp.path().to_path_buf();
            for part in ["linux-file-look", "thumbs", "v1", "entries"] {
                dir.push(part);
                let meta = std::fs::metadata(&dir).unwrap();
                assert!(meta.is_dir());
                assert_eq!(meta.uid(), euid);
                assert_eq!(meta.permissions().mode() & 0o7777, 0o700, "{dir:?}");
            }
            let meta = std::fs::metadata(&path).unwrap();
            assert!(meta.is_file());
            assert_eq!(meta.uid(), euid);
            assert_eq!(meta.permissions().mode() & 0o7777, 0o600);
        }

        drop(cache);
        seconds.store(1600, Ordering::SeqCst);
        let (clock, _) = Clock::manual(1600);
        let reopened = Cache::open_at_with_clock(
            temp.path().to_path_buf(),
            config(1024 * 1024, 10_000),
            clock,
        );
        let stats = reopened.stats();
        assert_eq!(stats.entries, 1);
        assert_eq!(stats.used_bytes, (CACHE_HEADER_LEN + data.len()) as u64);
        let hit = reopened.lookup(&key, &ident(1)).unwrap();
        assert_eq!(hit.data, data);
        assert_eq!(reopened.stats().hits, 1);
    }

    #[test]
    fn bad_entries_are_misses_removed_and_counted() {
        let temp = tempdir().unwrap();
        let (cache, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
        let data = payload(3, 500);
        let key = key_for(1);
        let path = entry_path(temp.path(), &key);
        assert!(put(&cache, 1, &data));
        let mut bytes = std::fs::read(&path).unwrap();
        let len = bytes.len();
        bytes[len - 5] ^= 0x7F;
        std::fs::write(&path, &bytes).unwrap();
        assert!(cache.lookup(&key, &ident(1)).is_none());
        assert!(!path.exists());
        let stats = cache.stats();
        assert_eq!(stats.misses, 1);
        assert_eq!(stats.errors, 1);
        assert_eq!(stats.entries, 0);
        assert_eq!(stats.used_bytes, 0);

        // A wrong version or wrong digest is also rejected and removed.
        assert!(put(&cache, 1, &data));
        let mut bytes = std::fs::read(&path).unwrap();
        bytes[8] = 9;
        std::fs::write(&path, &bytes).unwrap();
        assert!(cache.lookup(&key, &ident(1)).is_none());
        assert!(!path.exists());
        assert_eq!(cache.stats().errors, 2);

        // A corrupt entry discovered during handshake maintenance is removed.
        assert!(put(&cache, 1, &data));
        let mut bytes = std::fs::read(&path).unwrap();
        let len = bytes.len();
        bytes[len - 1] ^= 1;
        std::fs::write(&path, &bytes).unwrap();
        drop(cache);
        let (reopened, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
        let stats = reopened.stats();
        assert_eq!(stats.entries, 0);
        assert_eq!(stats.used_bytes, 0);
        assert!(stats.errors >= 1);
        assert!(!path.exists());
    }

    #[cfg(unix)]
    #[test]
    fn unix_rejects_symlinks_wrong_modes_and_replaced_entries_dir() {
        use std::os::unix::fs::{symlink, PermissionsExt};

        // Wrong entry permissions: miss + unlink; unlocked source/victim is not touched.
        let temp = tempdir().unwrap();
        let (cache, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
        let key = key_for(1);
        assert!(put(&cache, 1, &payload(1, 300)));
        let path = entry_path(temp.path(), &key);
        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o644)).unwrap();
        assert!(cache.lookup(&key, &ident(1)).is_none());
        assert!(!path.exists());
        assert_eq!(cache.stats().errors, 1);

        // A symlink squatting at an entry name is unlinked without touching its target.
        let victim = temp.path().join("victim.txt");
        std::fs::write(&victim, b"do not delete").unwrap();
        symlink(&victim, &path).unwrap();
        assert!(cache.lookup(&key, &ident(1)).is_none());
        assert!(std::fs::symlink_metadata(&path).is_err());
        assert_eq!(std::fs::read(&victim).unwrap(), b"do not delete");

        // Wrong directory mode disables the cache on open.
        let temp_mode = tempdir().unwrap();
        let (cache, _) = manual_cache(temp_mode.path(), 1024 * 1024, 10_000, 1000);
        assert!(put(&cache, 1, &payload(1, 300)));
        drop(cache);
        let v1 = temp_mode.path().join("linux-file-look/thumbs/v1");
        std::fs::set_permissions(&v1, std::fs::Permissions::from_mode(0o755)).unwrap();
        let (disabled, _) = manual_cache(temp_mode.path(), 1024 * 1024, 10_000, 1000);
        let stats = disabled.stats();
        assert!(!stats.enabled && !stats.safe);
        assert!(!put(&disabled, 2, &payload(2, 300)));
        assert!(disabled.lookup(&key_for(2), &ident(2)).is_none());

        // v1 replaced by a symlink: reject, never create entries in the target.
        let temp_link = tempdir().unwrap();
        let outside = tempdir().unwrap();
        let base = temp_link.path();
        let look = base.join("linux-file-look");
        let thumbs = look.join("thumbs");
        std::fs::create_dir(&look).unwrap();
        std::fs::set_permissions(&look, std::fs::Permissions::from_mode(0o700)).unwrap();
        std::fs::create_dir(&thumbs).unwrap();
        std::fs::set_permissions(&thumbs, std::fs::Permissions::from_mode(0o700)).unwrap();
        std::fs::set_permissions(outside.path(), std::fs::Permissions::from_mode(0o700)).unwrap();
        symlink(outside.path(), thumbs.join("v1")).unwrap();
        let (rejected, _) = manual_cache(base, 1024 * 1024, 10_000, 1000);
        let stats = rejected.stats();
        assert!(!stats.enabled && !stats.safe);
        assert!(!put(&rejected, 1, &payload(1, 300)));
        assert!(!outside.path().join("entries").exists());

        // entries itself replaced by a symlink after open: lookup disables and
        // clear refuses to follow or delete the outside target.
        let temp_replace = tempdir().unwrap();
        let (cache, _) = manual_cache(temp_replace.path(), 1024 * 1024, 10_000, 1000);
        assert!(put(&cache, 1, &payload(1, 300)));
        let entries = entries_dir(temp_replace.path());
        let moved = entries.with_file_name("entries-old");
        std::fs::rename(&entries, &moved).unwrap();
        let target = tempdir().unwrap();
        std::fs::write(target.path().join("keep.txt"), b"keep").unwrap();
        symlink(target.path(), &entries).unwrap();
        assert!(cache.lookup(&key_for(1), &ident(1)).is_none());
        let stats = cache.stats();
        assert!(!stats.enabled && !stats.safe);
        assert_eq!(cache.clear(), (0, 0));
        assert_eq!(
            std::fs::read(target.path().join("keep.txt")).unwrap(),
            b"keep"
        );
        assert!(!target.path().join(key_to_name(&key_for(1))).exists());
    }

    #[test]
    fn lru_eviction_refreshes_mtime_on_hit() {
        let temp = tempdir().unwrap();
        let data = payload(5, 1000);
        let entry_size = (CACHE_HEADER_LEN + data.len()) as u64;
        let max_bytes = entry_size * 2;
        let (cache, seconds) = manual_cache(temp.path(), max_bytes, 10_000, 1000);
        let k1 = key_for(1);
        let k2 = key_for(2);
        let k3 = key_for(3);
        assert!(put(&cache, 1, &data));
        seconds.store(1001, Ordering::SeqCst);
        assert!(put(&cache, 2, &data));
        seconds.store(1002, Ordering::SeqCst);
        assert!(cache.lookup(&k1, &ident(1)).is_some(), "hit refreshes k1");
        seconds.store(1003, Ordering::SeqCst);
        assert!(put(&cache, 3, &data));
        let stats = cache.stats();
        assert_eq!(stats.entries, 2);
        assert_eq!(stats.used_bytes, max_bytes);
        assert_eq!(stats.evictions, 1);
        assert!(cache.lookup(&k1, &ident(1)).is_some());
        assert!(cache.lookup(&k3, &ident(3)).is_some());
        assert!(
            !entry_path(temp.path(), &k2).exists(),
            "least recently used k2 evicted"
        );
        assert!(cache.lookup(&k2, &ident(2)).is_none());
        let files: Vec<_> = std::fs::read_dir(entries_dir(temp.path()))
            .unwrap()
            .map(|e| e.unwrap().file_name())
            .collect();
        assert_eq!(files.len(), 2);
        assert!(files
            .iter()
            .all(|name| !name.to_string_lossy().starts_with(".tmp-")));
    }

    #[test]
    fn ttl_expires_on_lookup_maintenance_and_reopen() {
        let temp = tempdir().unwrap();
        let data = payload(8, 400);
        let key = key_for(1);
        let path = entry_path(temp.path(), &key);
        let (cache, seconds) = manual_cache(temp.path(), 1024 * 1024, 10, 1000);
        assert!(put(&cache, 1, &data));
        seconds.store(1009, Ordering::SeqCst);
        assert!(cache.lookup(&key, &ident(1)).is_some());
        seconds.store(1011, Ordering::SeqCst);
        assert!(cache.lookup(&key, &ident(1)).is_none());
        assert!(!path.exists());
        let stats = cache.stats();
        assert_eq!(stats.evictions, 1);
        assert_eq!(stats.entries, 0);

        // Long-session maintenance expires entries without any lookup.
        seconds.store(1011, Ordering::SeqCst);
        assert!(put(&cache, 2, &data));
        let k2 = key_for(2);
        seconds.store(1100, Ordering::SeqCst);
        cache.maintenance_tick();
        assert!(!entry_path(temp.path(), &k2).exists());
        assert_eq!(cache.stats().entries, 0);
        assert!(cache.stats().evictions >= 2);

        // Expired entries are also cleaned during a later open (handshake).
        let (cache_long, seconds_long) = manual_cache(temp.path(), 1024 * 1024, 1000, 1100);
        assert!(put(&cache_long, 3, &data));
        let k3 = key_for(3);
        drop(cache_long);
        seconds_long.store(2200, Ordering::SeqCst);
        let (clock, _) = Clock::manual(2200);
        let reopened =
            Cache::open_at_with_clock(temp.path().to_path_buf(), config(1024 * 1024, 1000), clock);
        assert!(!entry_path(temp.path(), &k3).exists());
        assert_eq!(reopened.stats().entries, 0);
        assert!(reopened.stats().evictions >= 1);
    }

    #[test]
    fn clear_only_removes_helper_entries_and_temps() {
        let temp = tempdir().unwrap();
        let (cache, _) = manual_cache(temp.path(), 1024 * 1024, 10_000, 1000);
        let data = payload(4, 700);
        let k1 = key_for(1);
        let k2 = key_for(2);
        assert!(put(&cache, 1, &data));
        assert!(put(&cache, 2, &data));
        let entries = entries_dir(temp.path());
        let v1 = entries.parent().unwrap();
        std::fs::write(entries.join(".tmp-orphan"), b"temp").unwrap();
        std::fs::write(entries.join("unrelated.txt"), b"keep me").unwrap();
        std::fs::write(v1.join("root-note.txt"), b"root keep").unwrap();
        let outside = temp.path().join("victim.txt");
        std::fs::write(&outside, b"victim").unwrap();
        #[cfg(unix)]
        std::os::unix::fs::symlink(&outside, entries.join(key_to_name(&key_for(3)))).unwrap();

        let (removed_bytes, removed_entries) = cache.clear();
        assert!(removed_entries >= 3, "{removed_entries}");
        assert!(removed_bytes >= (data.len() * 2) as u64);
        assert!(!entries.join(key_to_name(&k1)).exists());
        assert!(!entries.join(key_to_name(&k2)).exists());
        assert!(!entries.join(".tmp-orphan").exists());
        assert_eq!(
            std::fs::read(entries.join("unrelated.txt")).unwrap(),
            b"keep me"
        );
        assert_eq!(
            std::fs::read(v1.join("root-note.txt")).unwrap(),
            b"root keep"
        );
        assert_eq!(std::fs::read(&outside).unwrap(), b"victim");
        let stats = cache.stats();
        assert_eq!(stats.entries, 0);
        assert_eq!(stats.used_bytes, 0);
        assert!(stats.enabled && stats.safe);
    }

    #[test]
    fn parallel_hostile_read_write_and_multi_instance_writes() {
        let temp = tempdir().unwrap();
        let data_len = 800usize;
        let entry_size = (CACHE_HEADER_LEN + data_len) as u64;
        let max_bytes = entry_size * 6;
        let clock = Clock::system();
        let cache = Arc::new(Cache::open_at_with_clock(
            temp.path().to_path_buf(),
            config(max_bytes, 10_000),
            clock,
        ));
        let mut handles = Vec::new();
        for thread_id in 0..4u64 {
            let cache = Arc::clone(&cache);
            handles.push(std::thread::spawn(move || {
                for round in 0..25u64 {
                    let seed = (thread_id + round) % 6;
                    let data = payload(seed as u8, data_len);
                    let _ = put(&cache, seed, &data);
                    if let Some(hit) = cache.lookup(&key_for(seed), &ident(seed)) {
                        assert_eq!(hit.data, data, "torn/corrupt read for seed {seed}");
                    }
                    assert!(cache.stats().used_bytes <= max_bytes);
                }
            }));
        }
        for handle in handles {
            handle.join().unwrap();
        }
        let stats = cache.stats();
        assert!(stats.entries <= 6);
        assert!(stats.used_bytes <= max_bytes);
        assert!(stats.enabled && stats.safe);
        for name in std::fs::read_dir(entries_dir(temp.path())).unwrap() {
            let name = name.unwrap().file_name();
            assert!(!name.to_string_lossy().starts_with(".tmp-"));
        }

        // Independent Cache instances (like separate helper processes) race
        // atomic renames into the same entries directory.
        let temp2 = tempdir().unwrap();
        let mut handles = Vec::new();
        for thread_id in 0..3u64 {
            let base = temp2.path().to_path_buf();
            handles.push(std::thread::spawn(move || {
                let cache = Cache::open_at(base, config(4 * 1024 * 1024, 10_000));
                for i in 0..10u64 {
                    let seed = thread_id * 10 + i;
                    let data = payload(seed as u8, 800);
                    assert!(put(&cache, seed, &data));
                    if let Some(hit) = cache.lookup(&key_for(seed), &ident(seed)) {
                        assert_eq!(hit.data, data);
                    }
                }
            }));
        }
        for handle in handles {
            handle.join().unwrap();
        }
        let verify = Cache::open_at(temp2.path().to_path_buf(), config(4 * 1024 * 1024, 10_000));
        assert_eq!(verify.stats().entries, 30);
        for seed in 0..30u64 {
            let hit = verify.lookup(&key_for(seed), &ident(seed)).unwrap();
            assert_eq!(hit.data, payload(seed as u8, 800));
        }
    }

    #[test]
    fn unavailable_base_still_allows_callers_to_continue() {
        let temp = tempdir().unwrap();
        let not_a_dir = temp.path().join("cache-is-a-file");
        std::fs::write(&not_a_dir, b"x").unwrap();
        let cache = Cache::open_at(not_a_dir, config(1024 * 1024, 1000));
        let stats = cache.stats();
        assert!(!stats.enabled && !stats.safe);
        assert!(!put(&cache, 1, &payload(1, 100)));
        assert!(cache.lookup(&key_for(1), &ident(1)).is_none());
        assert_eq!(cache.clear(), (0, 0));
        cache.maintenance_tick();
    }

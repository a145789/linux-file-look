//! Owner-only persistent thumbnail cache with CRC/digest validation, atomic
//! writes and LRU/TTL maintenance.
//!
//! On Unix every managed directory is opened relative to its parent with
//! `O_DIRECTORY|O_NOFOLLOW`; entry checks and writes use `openat`/`fstatat`/
//! `renameat`/`unlinkat`. The `std::fs` backend is compiled only for Windows
//! unit tests, where Unix ownership/mode checks do not exist.

use std::collections::{HashMap, HashSet};
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use crc32fast::Hasher as Crc32;
use sha2::{Digest, Sha256};

use crate::protocol::{CacheStats, ThumbFormat, MAX_MAX_SIDE, MAX_THUMB_BYTES};
use crate::source::SourceIdentity;

pub const CACHE_HEADER_LEN: usize = 160;
pub const CACHE_HEADER_MAGIC: [u8; 8] = *b"LFLTHUMB";
pub const CACHE_ENTRY_VERSION: u16 = 1;
pub const CACHE_SPEC_VERSION: u16 = 1;
pub const CACHE_KEY_DOMAIN: &[u8] = b"linux-file-look/thumbs/v1";
pub const MAX_CACHE_ENTRY_BYTES: usize = CACHE_HEADER_LEN + MAX_THUMB_BYTES;
const CRC_OFFSET: usize = 156;
const HEADER_FLAGS_OFFSET: usize = 136;
const MAX_RECONCILE_ENTRIES: usize = 8192;
const FULL_VALIDATIONS_AT_OPEN: usize = 64;
const TEMP_STALE_SECS: u64 = 3600;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CacheConfig {
    pub max_bytes: u64,
    pub ttl_secs: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CachedThumbnail {
    pub format: ThumbFormat,
    pub width: u16,
    pub height: u16,
    pub data: Vec<u8>,
    pub sha256: [u8; 32],
}

#[derive(Clone)]
pub struct Clock {
    now: Arc<dyn Fn() -> SystemTime + Send + Sync>,
}

impl Clock {
    pub fn system() -> Self {
        Self {
            now: Arc::new(SystemTime::now),
        }
    }

    pub fn now(&self) -> SystemTime {
        (self.now)()
    }

    #[cfg(test)]
    pub(crate) fn manual(start_unix_secs: u64) -> (Self, Arc<std::sync::atomic::AtomicU64>) {
        use std::sync::atomic::{AtomicU64, Ordering};
        let seconds = Arc::new(AtomicU64::new(start_unix_secs));
        let clock_seconds = Arc::clone(&seconds);
        (
            Self {
                now: Arc::new(move || {
                    UNIX_EPOCH + Duration::from_secs(clock_seconds.load(Ordering::SeqCst))
                }),
            },
            seconds,
        )
    }
}

fn unix_secs(time: SystemTime) -> u64 {
    time.duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs())
        .unwrap_or(0)
}

fn key_to_name(key: &[u8; 32]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(64);
    for byte in key {
        out.push(HEX[(byte >> 4) as usize] as char);
        out.push(HEX[(byte & 0x0f) as usize] as char);
    }
    out
}

fn parse_entry_name(name: &str) -> Option<[u8; 32]> {
    let bytes = name.as_bytes();
    if bytes.len() != 64 {
        return None;
    }
    let hex_value = |b: u8| -> Option<u8> {
        match b {
            b'0'..=b'9' => Some(b - b'0'),
            b'a'..=b'f' => Some(b - b'a' + 10),
            _ => None,
        }
    };
    let mut key = [0u8; 32];
    for i in 0..32 {
        key[i] = (hex_value(bytes[i * 2])? << 4) | hex_value(bytes[i * 2 + 1])?;
    }
    Some(key)
}

fn is_temp_name(name: &str) -> bool {
    name.starts_with(".tmp-")
}

fn is_cache_name(name: &str) -> bool {
    is_temp_name(name) || parse_entry_name(name).is_some()
}

/// Persistent cache key: SHA-256 over a length-prefixed domain, spec version,
/// max side, JPEG quality, canonical path bytes and source identity.
pub fn cache_key(
    spec_version: u16,
    max_side: u16,
    jpeg_quality: u8,
    path_bytes: &[u8],
    identity: &SourceIdentity,
) -> [u8; 32] {
    let mut hasher = Sha256::new();
    hasher.update((CACHE_KEY_DOMAIN.len() as u32).to_le_bytes());
    hasher.update(CACHE_KEY_DOMAIN);
    hasher.update(spec_version.to_le_bytes());
    hasher.update(max_side.to_le_bytes());
    hasher.update([jpeg_quality]);
    hasher.update((path_bytes.len() as u32).to_le_bytes());
    hasher.update(path_bytes);
    hasher.update(identity.dev.to_le_bytes());
    hasher.update(identity.ino.to_le_bytes());
    hasher.update(identity.size.to_le_bytes());
    hasher.update(identity.mtime_ns.to_le_bytes());
    hasher.update(identity.ctime_ns.to_le_bytes());
    hasher.finalize().into()
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct CacheHeader {
    format: ThumbFormat,
    width: u16,
    height: u16,
    total_len: u32,
    created_unix_secs: u64,
    identity: SourceIdentity,
    key_digest: [u8; 32],
    payload_sha256: [u8; 32],
}

fn read_u16(bytes: &[u8], off: usize) -> u16 {
    u16::from_le_bytes([bytes[off], bytes[off + 1]])
}

fn read_u32(bytes: &[u8], off: usize) -> u32 {
    u32::from_le_bytes([bytes[off], bytes[off + 1], bytes[off + 2], bytes[off + 3]])
}

fn read_u64(bytes: &[u8], off: usize) -> u64 {
    u64::from_le_bytes([
        bytes[off],
        bytes[off + 1],
        bytes[off + 2],
        bytes[off + 3],
        bytes[off + 4],
        bytes[off + 5],
        bytes[off + 6],
        bytes[off + 7],
    ])
}

fn read_i64(bytes: &[u8], off: usize) -> i64 {
    i64::from_le_bytes([
        bytes[off],
        bytes[off + 1],
        bytes[off + 2],
        bytes[off + 3],
        bytes[off + 4],
        bytes[off + 5],
        bytes[off + 6],
        bytes[off + 7],
    ])
}

fn parse_header(raw: &[u8]) -> Result<CacheHeader, ()> {
    if raw.len() < CACHE_HEADER_LEN || raw[0..8] != CACHE_HEADER_MAGIC {
        return Err(());
    }
    if read_u16(raw, 8) != CACHE_ENTRY_VERSION
        || read_u16(raw, 10) != CACHE_HEADER_LEN as u16
        || read_u16(raw, 12) != CACHE_SPEC_VERSION
    {
        return Err(());
    }
    let format = ThumbFormat::from_u8(raw[14]).ok_or(())?;
    if !matches!(format, ThumbFormat::Jpeg | ThumbFormat::Png) || raw[15] != 0 {
        return Err(());
    }
    let width = read_u16(raw, 16);
    let height = read_u16(raw, 18);
    if width == 0 || height == 0 || width > MAX_MAX_SIDE || height > MAX_MAX_SIDE {
        return Err(());
    }
    let total_len = read_u32(raw, 20);
    if total_len == 0 || total_len as usize > MAX_THUMB_BYTES {
        return Err(());
    }
    let created_unix_secs = read_u64(raw, 24);
    let identity = SourceIdentity {
        dev: read_u64(raw, 32),
        ino: read_u64(raw, 40),
        size: read_u64(raw, 48),
        mtime_ns: read_i64(raw, 56),
        ctime_ns: read_i64(raw, 64),
    };
    let mut key_digest = [0u8; 32];
    key_digest.copy_from_slice(&raw[72..104]);
    let mut payload_sha256 = [0u8; 32];
    payload_sha256.copy_from_slice(&raw[104..136]);
    if raw[HEADER_FLAGS_OFFSET..156].iter().any(|b| *b != 0) {
        return Err(());
    }
    Ok(CacheHeader {
        format,
        width,
        height,
        total_len,
        created_unix_secs,
        identity,
        key_digest,
        payload_sha256,
    })
}

fn build_entry(
    format: ThumbFormat,
    width: u16,
    height: u16,
    created_unix_secs: u64,
    identity: &SourceIdentity,
    key: &[u8; 32],
    payload: &[u8],
) -> Vec<u8> {
    let mut header = [0u8; CACHE_HEADER_LEN];
    header[0..8].copy_from_slice(&CACHE_HEADER_MAGIC);
    header[8..10].copy_from_slice(&CACHE_ENTRY_VERSION.to_le_bytes());
    header[10..12].copy_from_slice(&(CACHE_HEADER_LEN as u16).to_le_bytes());
    header[12..14].copy_from_slice(&CACHE_SPEC_VERSION.to_le_bytes());
    header[14] = format as u8;
    header[16..18].copy_from_slice(&width.to_le_bytes());
    header[18..20].copy_from_slice(&height.to_le_bytes());
    header[20..24].copy_from_slice(&(payload.len() as u32).to_le_bytes());
    header[24..32].copy_from_slice(&created_unix_secs.to_le_bytes());
    header[32..40].copy_from_slice(&identity.dev.to_le_bytes());
    header[40..48].copy_from_slice(&identity.ino.to_le_bytes());
    header[48..56].copy_from_slice(&identity.size.to_le_bytes());
    header[56..64].copy_from_slice(&identity.mtime_ns.to_le_bytes());
    header[64..72].copy_from_slice(&identity.ctime_ns.to_le_bytes());
    header[72..104].copy_from_slice(key);
    let payload_digest: [u8; 32] = Sha256::digest(payload).into();
    header[104..136].copy_from_slice(&payload_digest);
    let mut crc = Crc32::new();
    crc.update(&header[..CRC_OFFSET]);
    crc.update(payload);
    header[CRC_OFFSET..CACHE_HEADER_LEN].copy_from_slice(&crc.finalize().to_le_bytes());

    let mut out = Vec::with_capacity(CACHE_HEADER_LEN + payload.len());
    out.extend_from_slice(&header);
    out.extend_from_slice(payload);
    out
}

fn validate_full<'a>(
    bytes: &'a [u8],
    expected_key: Option<&[u8; 32]>,
    expected_identity: Option<&SourceIdentity>,
) -> Result<(CacheHeader, &'a [u8]), ()> {
    let header = parse_header(bytes)?;
    let expected_len = CACHE_HEADER_LEN
        .checked_add(header.total_len as usize)
        .ok_or(())?;
    if bytes.len() != expected_len {
        return Err(());
    }
    if let Some(key) = expected_key {
        if &header.key_digest != key {
            return Err(());
        }
    }
    if let Some(identity) = expected_identity {
        if &header.identity != identity {
            return Err(());
        }
    }
    let payload = &bytes[CACHE_HEADER_LEN..];
    let mut crc = Crc32::new();
    crc.update(&bytes[..CRC_OFFSET]);
    crc.update(payload);
    let stored_crc = read_u32(bytes, CRC_OFFSET);
    if crc.finalize() != stored_crc {
        return Err(());
    }
    let computed: [u8; 32] = Sha256::digest(payload).into();
    if computed != header.payload_sha256 {
        return Err(());
    }
    Ok((header, payload))
}

fn validate_basic_header(bytes: &[u8], filename_key: &[u8; 32]) -> Result<CacheHeader, ()> {
    let header = parse_header(bytes)?;
    if &header.key_digest != filename_key {
        return Err(());
    }
    Ok(header)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct EntryMeta {
    size: u64,
    mtime: SystemTime,
    created_unix_secs: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum EntryReadError {
    Missing,
    Unsafe,
    Invalid,
    Io,
}

struct EntryRead {
    data: Vec<u8>,
    full_size: u64,
    mtime: SystemTime,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum EntryStat {
    Missing,
    Unsafe,
    Ok { size: u64, mtime: SystemTime },
}

#[cfg(unix)]
mod backend {
    use super::*;
    use std::ffi::{CStr, CString};
    use std::io::{Read, Write};
    use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd, RawFd};
    use std::os::unix::ffi::OsStrExt;
    use std::path::Path;
    use std::sync::atomic::{AtomicU64, Ordering};

    pub struct Backend {
        root: OwnedFd,
        entries: OwnedFd,
    }

    static TEMP_COUNTER: AtomicU64 = AtomicU64::new(1);

    fn last_errno() -> i32 {
        std::io::Error::last_os_error().raw_os_error().unwrap_or(0)
    }

    fn cstring_path(path: &Path) -> std::io::Result<CString> {
        CString::new(path.as_os_str().as_bytes())
            .map_err(|_| std::io::Error::new(std::io::ErrorKind::InvalidInput, "NUL in path"))
    }

    fn stat_fd(fd: RawFd) -> std::io::Result<libc::stat> {
        let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
        // SAFETY: fstat initializes the supplied stat structure on success.
        let rc = unsafe { libc::fstat(fd, st.as_mut_ptr()) };
        if rc != 0 {
            return Err(std::io::Error::last_os_error());
        }
        // SAFETY: rc == 0.
        Ok(unsafe { st.assume_init() })
    }

    fn stat_at(dir: RawFd, name: &CStr) -> Result<libc::stat, i32> {
        let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
        // SAFETY: fstatat writes st and reads name.
        let rc = unsafe {
            libc::fstatat(
                dir,
                name.as_ptr(),
                st.as_mut_ptr(),
                libc::AT_SYMLINK_NOFOLLOW,
            )
        };
        if rc != 0 {
            return Err(last_errno());
        }
        // SAFETY: rc == 0.
        Ok(unsafe { st.assume_init() })
    }

    fn stat_mtime(st: &libc::stat) -> SystemTime {
        let sec = st.st_mtime as i64;
        let nsec = (st.st_mtime_nsec as i64).clamp(0, 999_999_999) as u32;
        if sec >= 0 {
            UNIX_EPOCH + Duration::new(sec as u64, nsec)
        } else {
            let magnitude = Duration::new(sec.unsigned_abs(), nsec);
            UNIX_EPOCH.checked_sub(magnitude).unwrap_or(UNIX_EPOCH)
        }
    }

    fn timespec_parts(time: SystemTime) -> (i64, i64) {
        match time.duration_since(UNIX_EPOCH) {
            Ok(d) => (d.as_secs() as i64, d.subsec_nanos() as i64),
            Err(_) => (0, 0),
        }
    }

    fn validate_dir_fd(fd: RawFd, newly_created: bool) -> std::io::Result<()> {
        if newly_created {
            // Make our own directory exactly 0700 even under a restrictive umask.
            // SAFETY: fd is an open directory we just created.
            let rc = unsafe { libc::fchmod(fd, 0o700) };
            if rc != 0 {
                return Err(std::io::Error::last_os_error());
            }
        }
        let st = stat_fd(fd)?;
        if (st.st_mode & libc::S_IFMT) != libc::S_IFDIR
            || st.st_uid != unsafe { libc::geteuid() }
            || (st.st_mode & 0o7777) != 0o700
        {
            return Err(std::io::Error::new(
                std::io::ErrorKind::PermissionDenied,
                "unsafe cache directory owner/mode/type",
            ));
        }
        Ok(())
    }

    fn open_base(base: &Path) -> std::io::Result<OwnedFd> {
        let cbase = cstring_path(base)?;
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC | libc::O_NOFOLLOW;
        // SAFETY: cbase is a valid C string.
        let mut fd = unsafe { libc::open(cbase.as_ptr(), flags) };
        if fd < 0 && last_errno() == libc::ENOENT {
            std::fs::create_dir_all(base)?;
            // SAFETY: same valid path; retry after creating the base directory.
            fd = unsafe { libc::open(cbase.as_ptr(), flags) };
        }
        if fd < 0 {
            return Err(std::io::Error::last_os_error());
        }
        // SAFETY: fd is newly owned.
        let owned = unsafe { OwnedFd::from_raw_fd(fd) };
        let st = stat_fd(owned.as_raw_fd())?;
        if (st.st_mode & libc::S_IFMT) != libc::S_IFDIR || st.st_uid != unsafe { libc::geteuid() } {
            return Err(std::io::Error::new(
                std::io::ErrorKind::PermissionDenied,
                "unsafe cache base directory",
            ));
        }
        Ok(owned)
    }

    fn open_or_create_child(parent: RawFd, name: &CStr) -> std::io::Result<OwnedFd> {
        // SAFETY: mkdirat takes a valid parent fd and C string.
        let rc = unsafe { libc::mkdirat(parent, name.as_ptr(), 0o700) };
        let newly_created = if rc == 0 {
            true
        } else if last_errno() == libc::EEXIST {
            false
        } else {
            return Err(std::io::Error::last_os_error());
        };
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC;
        // SAFETY: parent is valid and name is a NUL-terminated single component.
        let fd = unsafe { libc::openat(parent, name.as_ptr(), flags) };
        if fd < 0 {
            return Err(std::io::Error::last_os_error());
        }
        // SAFETY: freshly opened fd has exclusive ownership.
        let owned = unsafe { OwnedFd::from_raw_fd(fd) };
        validate_dir_fd(owned.as_raw_fd(), newly_created)?;
        Ok(owned)
    }

    fn open_entry_fd(entries_fd: RawFd, name: &str) -> Result<OwnedFd, EntryReadError> {
        let cname = CString::new(name).map_err(|_| EntryReadError::Unsafe)?;
        let flags = libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK;
        // SAFETY: entries_fd is a valid directory fd and cname has no NUL.
        let fd = unsafe { libc::openat(entries_fd, cname.as_ptr(), flags) };
        if fd < 0 {
            let errno = last_errno();
            return Err(if errno == libc::ENOENT {
                EntryReadError::Missing
            } else if errno == libc::EIO {
                EntryReadError::Io
            } else {
                EntryReadError::Unsafe
            });
        }
        // SAFETY: fd is newly returned and exclusively owned.
        let owned = unsafe { OwnedFd::from_raw_fd(fd) };
        let st = stat_fd(owned.as_raw_fd()).map_err(|_| EntryReadError::Io)?;
        if (st.st_mode & libc::S_IFMT) != libc::S_IFREG
            || st.st_uid != unsafe { libc::geteuid() }
            || (st.st_mode & 0o7777) != 0o600
        {
            return Err(EntryReadError::Unsafe);
        }
        Ok(owned)
    }

    fn temp_nonce() -> u64 {
        let mut value = 0u64;
        // SAFETY: getrandom writes at most 8 bytes into a valid stack buffer.
        let rc = unsafe {
            libc::getrandom(
                &mut value as *mut u64 as *mut libc::c_void,
                std::mem::size_of::<u64>(),
                0,
            )
        };
        if rc == std::mem::size_of::<u64>() as isize {
            return value;
        }
        let counter = TEMP_COUNTER.fetch_add(1, Ordering::Relaxed);
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_nanos() as u64)
            .unwrap_or(0);
        let pid = std::process::id() as u64;
        counter.wrapping_mul(0x9e37_79b9_7f4a_7c15)
            ^ nanos.rotate_left(17)
            ^ pid.rotate_left(41)
            ^ value
    }

    impl Backend {
        pub fn open(base: &Path) -> std::io::Result<Self> {
            let mut current = open_base(base)?;
            for component in [&b"linux-file-look"[..], b"thumbs", b"v1", b"entries"] {
                let name = CString::new(component).expect("static component has no NUL");
                current = open_or_create_child(current.as_raw_fd(), &name)?;
                if component != b"entries" {
                    // Keep the previous directory alive only until this child
                    // is opened; the final two fds are retained below.
                }
                if component == b"v1" {
                    // We need both v1 and entries; stash v1 temporarily.
                    let root = current;
                    let entries_name = CString::new("entries").unwrap();
                    let entries = open_or_create_child(root.as_raw_fd(), &entries_name)?;
                    return Ok(Self { root, entries });
                }
            }
            unreachable!("loop returns at v1");
        }

        pub fn verify_live(&self) -> bool {
            let Ok(root_st) = stat_fd(self.root.as_raw_fd()) else {
                return false;
            };
            let Ok(entries_st) = stat_fd(self.entries.as_raw_fd()) else {
                return false;
            };
            let euid = unsafe { libc::geteuid() };
            for st in [&root_st, &entries_st] {
                if (st.st_mode & libc::S_IFMT) != libc::S_IFDIR
                    || st.st_uid != euid
                    || (st.st_mode & 0o7777) != 0o700
                {
                    return false;
                }
            }
            let entries_name = CString::new("entries").unwrap();
            let Ok(at_path) = stat_at(self.root.as_raw_fd(), &entries_name) else {
                return false;
            };
            (at_path.st_mode & libc::S_IFMT) == libc::S_IFDIR
                && at_path.st_uid == euid
                && (at_path.st_mode & 0o7777) == 0o700
                && at_path.st_dev == entries_st.st_dev
                && at_path.st_ino == entries_st.st_ino
        }

        pub fn list_cache_names(&self) -> std::io::Result<Vec<String>> {
            // SAFETY: dup returns a fresh fd that fdopendir takes ownership of.
            let dup_fd = unsafe { libc::dup(self.entries.as_raw_fd()) };
            if dup_fd < 0 {
                return Err(std::io::Error::last_os_error());
            }
            // SAFETY: dup_fd is valid and not used elsewhere.
            let dir = unsafe { libc::fdopendir(dup_fd) };
            if dir.is_null() {
                let err = std::io::Error::last_os_error();
                // SAFETY: fdopendir failed, so dup_fd is still ours.
                unsafe { libc::close(dup_fd) };
                return Err(err);
            }
            let mut names = Vec::new();
            loop {
                // SAFETY: dir is valid; readdir returns a pointer valid until
                // the next call and we copy the name immediately.
                let entry = unsafe { libc::readdir(dir) };
                if entry.is_null() {
                    break;
                }
                // SAFETY: d_name is a NUL-terminated array inside dirent.
                let raw = unsafe { CStr::from_ptr((*entry).d_name.as_ptr()) }.to_bytes();
                if let Ok(name) = std::str::from_utf8(raw) {
                    if is_cache_name(name) {
                        names.push(name.to_owned());
                    }
                }
            }
            // SAFETY: dir owns dup_fd and is no longer used.
            unsafe { libc::closedir(dir) };
            names.sort();
            Ok(names)
        }

        pub fn stat_existing(&self, name: &str) -> EntryStat {
            let cname = match CString::new(name) {
                Ok(n) => n,
                Err(_) => return EntryStat::Unsafe,
            };
            let flags = libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK;
            // SAFETY: entries fd and cname are valid.
            let fd = unsafe { libc::openat(self.entries.as_raw_fd(), cname.as_ptr(), flags) };
            if fd < 0 {
                return if last_errno() == libc::ENOENT {
                    EntryStat::Missing
                } else {
                    EntryStat::Unsafe
                };
            }
            // SAFETY: newly owned fd.
            let owned = unsafe { OwnedFd::from_raw_fd(fd) };
            match stat_fd(owned.as_raw_fd()) {
                Ok(st)
                    if (st.st_mode & libc::S_IFMT) == libc::S_IFREG
                        && st.st_uid == unsafe { libc::geteuid() }
                        && (st.st_mode & 0o7777) == 0o600
                        && st.st_size >= CACHE_HEADER_LEN as i64
                        && st.st_size <= MAX_CACHE_ENTRY_BYTES as i64 =>
                {
                    EntryStat::Ok {
                        size: st.st_size as u64,
                        mtime: stat_mtime(&st),
                    }
                }
                Ok(_) => EntryStat::Unsafe,
                Err(_) => EntryStat::Unsafe,
            }
        }

        pub fn read_exact_entry(
            &self,
            name: &str,
            header_only: bool,
        ) -> Result<EntryRead, EntryReadError> {
            let owned = open_entry_fd(self.entries.as_raw_fd(), name)?;
            let st = stat_fd(owned.as_raw_fd()).map_err(|_| EntryReadError::Io)?;
            let size = st.st_size;
            if size < CACHE_HEADER_LEN as i64 || size > MAX_CACHE_ENTRY_BYTES as i64 {
                return Err(EntryReadError::Invalid);
            }
            let mtime = stat_mtime(&st);
            let read_len = if header_only {
                CACHE_HEADER_LEN
            } else {
                size as usize
            };
            // SAFETY: owned is an exclusively owned regular-file fd.
            let mut file = unsafe { std::fs::File::from_raw_fd(owned.into_raw_fd()) };
            let mut data = vec![0u8; read_len];
            file.read_exact(&mut data).map_err(|_| EntryReadError::Io)?;
            Ok(EntryRead {
                data,
                full_size: size as u64,
                mtime,
            })
        }

        pub fn write_atomic(&self, name: &str, bytes: &[u8]) -> std::io::Result<()> {
            let final_name = CString::new(name)
                .map_err(|_| std::io::Error::new(std::io::ErrorKind::InvalidInput, "NUL name"))?;
            let pid = std::process::id();
            let mut last_error: Option<std::io::Error> = None;
            for _ in 0..8 {
                let tmp_name = format!(".tmp-{pid:x}-{:016x}", temp_nonce());
                let ctmp = CString::new(tmp_name.clone()).unwrap();
                let flags = libc::O_WRONLY
                    | libc::O_CREAT
                    | libc::O_EXCL
                    | libc::O_NOFOLLOW
                    | libc::O_CLOEXEC;
                // SAFETY: entries fd/cname valid, mode is passed for O_CREAT.
                let fd = unsafe {
                    libc::openat(
                        self.entries.as_raw_fd(),
                        ctmp.as_ptr(),
                        flags,
                        0o600 as libc::c_uint,
                    )
                };
                if fd < 0 {
                    let err = std::io::Error::last_os_error();
                    let retry = err.raw_os_error() == Some(libc::EEXIST);
                    last_error = Some(err);
                    if retry {
                        continue;
                    }
                    break;
                }
                // SAFETY: fd is newly owned.
                let owned = unsafe { OwnedFd::from_raw_fd(fd) };
                let raw_fd = owned.as_raw_fd();
                // SAFETY: fchmod on our new private file.
                if unsafe { libc::fchmod(raw_fd, 0o600) } != 0 {
                    let err = std::io::Error::last_os_error();
                    // SAFETY: best-effort cleanup of our own temp name.
                    unsafe { libc::unlinkat(self.entries.as_raw_fd(), ctmp.as_ptr(), 0) };
                    return Err(err);
                }
                // SAFETY: exclusive ownership of the fd.
                let mut file = unsafe { std::fs::File::from_raw_fd(owned.into_raw_fd()) };
                let write_result = (|| -> std::io::Result<()> {
                    file.write_all(bytes)?;
                    file.sync_all()?;
                    Ok(())
                })();
                drop(file);
                if let Err(err) = write_result {
                    // SAFETY: remove only our just-created temp file.
                    unsafe { libc::unlinkat(self.entries.as_raw_fd(), ctmp.as_ptr(), 0) };
                    return Err(err);
                }
                // SAFETY: both names are single components in the opened dir.
                let renamed = unsafe {
                    libc::renameat(
                        self.entries.as_raw_fd(),
                        ctmp.as_ptr(),
                        self.entries.as_raw_fd(),
                        final_name.as_ptr(),
                    )
                };
                if renamed != 0 {
                    let err = std::io::Error::last_os_error();
                    // SAFETY: cleanup our temp name after failed rename.
                    unsafe { libc::unlinkat(self.entries.as_raw_fd(), ctmp.as_ptr(), 0) };
                    last_error = Some(err);
                    break;
                }
                // Best-effort directory durability. The entry is already
                // atomically visible and fully fsynced.
                // SAFETY: fsync on an open directory fd.
                unsafe { libc::fsync(self.entries.as_raw_fd()) };
                return Ok(());
            }
            Err(last_error.unwrap_or_else(|| {
                std::io::Error::new(std::io::ErrorKind::AlreadyExists, "temp name collision")
            }))
        }

        pub fn remove(&self, name: &str) -> std::io::Result<()> {
            let cname = CString::new(name)
                .map_err(|_| std::io::Error::new(std::io::ErrorKind::InvalidInput, "NUL name"))?;
            // unlinkat never follows a symlink.
            // SAFETY: entries fd and cname valid.
            let rc = unsafe { libc::unlinkat(self.entries.as_raw_fd(), cname.as_ptr(), 0) };
            if rc == 0 {
                return Ok(());
            }
            let err = std::io::Error::last_os_error();
            match err.raw_os_error() {
                Some(libc::ENOENT) => Ok(()),
                Some(libc::EISDIR) | Some(libc::EPERM) => {
                    // A directory squatting at a cache name: remove only if
                    // empty, never recursively.
                    // SAFETY: same name, AT_REMOVEDIR prevents following links.
                    let rc2 = unsafe {
                        libc::unlinkat(self.entries.as_raw_fd(), cname.as_ptr(), libc::AT_REMOVEDIR)
                    };
                    if rc2 == 0 || last_errno() == libc::ENOENT {
                        Ok(())
                    } else {
                        Err(std::io::Error::last_os_error())
                    }
                }
                _ => Err(err),
            }
        }

        pub fn set_mtime(&self, name: &str, time: SystemTime) -> std::io::Result<()> {
            let owned = open_entry_fd(self.entries.as_raw_fd(), name).map_err(|_| {
                std::io::Error::new(std::io::ErrorKind::PermissionDenied, "unsafe entry")
            })?;
            let (secs, nsecs) = timespec_parts(time);
            let times = [
                libc::timespec {
                    tv_sec: 0,
                    tv_nsec: libc::UTIME_OMIT,
                },
                libc::timespec {
                    tv_sec: secs as _,
                    tv_nsec: nsecs as _,
                },
            ];
            // SAFETY: fd refers to our validated regular file; times is valid.
            let rc = unsafe { libc::futimens(owned.as_raw_fd(), times.as_ptr()) };
            if rc != 0 {
                return Err(std::io::Error::last_os_error());
            }
            Ok(())
        }

        fn raw_object_size(entries_fd: RawFd, name: &str) -> u64 {
            let Ok(cname) = CString::new(name) else {
                return 0;
            };
            let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
            // SAFETY: lstat-style fstatat on one entry.
            let rc = unsafe {
                libc::fstatat(
                    entries_fd,
                    cname.as_ptr(),
                    st.as_mut_ptr(),
                    libc::AT_SYMLINK_NOFOLLOW,
                )
            };
            if rc != 0 {
                return 0;
            }
            // SAFETY: rc == 0.
            let st = unsafe { st.assume_init() };
            if (st.st_mode & libc::S_IFMT) == libc::S_IFREG && st.st_size > 0 {
                st.st_size as u64
            } else {
                0
            }
        }

        pub fn clear_names(&self) -> std::io::Result<(u64, u64)> {
            let names = self.list_cache_names()?;
            let mut removed_bytes = 0u64;
            let mut removed_entries = 0u64;
            for name in names {
                let size = Self::raw_object_size(self.entries.as_raw_fd(), &name);
                if self.remove(&name).is_ok() {
                    removed_bytes = removed_bytes.saturating_add(size);
                    removed_entries = removed_entries.saturating_add(1);
                }
            }
            // SAFETY: best-effort directory fsync on our opened entries fd.
            unsafe { libc::fsync(self.entries.as_raw_fd()) };
            Ok((removed_bytes, removed_entries))
        }

        pub fn cleanup_stale_temps(&self, now: SystemTime) -> (u64, u64) {
            let Ok(names) = self.list_cache_names() else {
                return (0, 0);
            };
            let mut bytes = 0u64;
            let mut count = 0u64;
            for name in names {
                if !is_temp_name(&name) {
                    continue;
                }
                let Ok(cname) = CString::new(name.as_str()) else {
                    continue;
                };
                let Ok(st) = stat_at(self.entries.as_raw_fd(), &cname) else {
                    continue;
                };
                let mtime = stat_mtime(&st);
                let stale = now
                    .duration_since(mtime)
                    .map(|age| age >= Duration::from_secs(TEMP_STALE_SECS))
                    .unwrap_or(false);
                if !stale {
                    continue;
                }
                let size = if (st.st_mode & libc::S_IFMT) == libc::S_IFREG && st.st_size > 0 {
                    st.st_size as u64
                } else {
                    0
                };
                if self.remove(&name).is_ok() {
                    bytes = bytes.saturating_add(size);
                    count += 1;
                }
            }
            (bytes, count)
        }
    }
}

#[cfg(not(unix))]
mod backend {
    use super::*;
    use std::io::{Read, Write};
    use std::path::{Path, PathBuf};
    use std::sync::atomic::{AtomicU64, Ordering};

    pub struct Backend {
        entries: PathBuf,
        root: PathBuf,
    }

    static TEMP_COUNTER: AtomicU64 = AtomicU64::new(1);

    fn reject_symlink_or_non_dir(path: &Path) -> std::io::Result<()> {
        let meta = std::fs::symlink_metadata(path)?;
        if meta.file_type().is_symlink() || !meta.is_dir() {
            return Err(std::io::Error::new(
                std::io::ErrorKind::PermissionDenied,
                "unsafe cache directory",
            ));
        }
        Ok(())
    }

    impl Backend {
        pub fn open(base: &Path) -> std::io::Result<Self> {
            std::fs::create_dir_all(base)?;
            let mut current = base.to_path_buf();
            for component in ["linux-file-look", "thumbs", "v1", "entries"] {
                current.push(component);
                match std::fs::create_dir(&current) {
                    Ok(()) => {}
                    Err(err) if err.kind() == std::io::ErrorKind::AlreadyExists => {}
                    Err(err) => return Err(err),
                }
                // Every managed component must be a real directory, not a link.
                reject_symlink_or_non_dir(&current)?;
            }
            let entries = current;
            let root = entries.parent().unwrap().to_path_buf();
            Ok(Self { entries, root })
        }

        pub fn verify_live(&self) -> bool {
            reject_symlink_or_non_dir(&self.root).is_ok()
                && reject_symlink_or_non_dir(&self.entries).is_ok()
        }

        pub fn list_cache_names(&self) -> std::io::Result<Vec<String>> {
            let mut names = Vec::new();
            for entry in std::fs::read_dir(&self.entries)? {
                let entry = entry?;
                if let Some(name) = entry.file_name().to_str() {
                    if is_cache_name(name) {
                        names.push(name.to_owned());
                    }
                }
            }
            names.sort();
            Ok(names)
        }

        pub fn stat_existing(&self, name: &str) -> EntryStat {
            let path = self.entries.join(name);
            let meta = match std::fs::symlink_metadata(&path) {
                Ok(m) => m,
                Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
                    return EntryStat::Missing
                }
                Err(_) => return EntryStat::Unsafe,
            };
            if meta.file_type().is_symlink()
                || !meta.is_file()
                || meta.len() < CACHE_HEADER_LEN as u64
                || meta.len() > MAX_CACHE_ENTRY_BYTES as u64
            {
                return EntryStat::Unsafe;
            }
            EntryStat::Ok {
                size: meta.len(),
                mtime: meta.modified().unwrap_or(UNIX_EPOCH),
            }
        }

        pub fn read_exact_entry(
            &self,
            name: &str,
            header_only: bool,
        ) -> Result<EntryRead, EntryReadError> {
            let path = self.entries.join(name);
            let lstat = std::fs::symlink_metadata(&path).map_err(|err| {
                if err.kind() == std::io::ErrorKind::NotFound {
                    EntryReadError::Missing
                } else {
                    EntryReadError::Io
                }
            })?;
            if lstat.file_type().is_symlink() || !lstat.is_file() {
                return Err(EntryReadError::Unsafe);
            }
            let size = lstat.len();
            if size < CACHE_HEADER_LEN as u64 || size > MAX_CACHE_ENTRY_BYTES as u64 {
                return Err(EntryReadError::Invalid);
            }
            let mut file = std::fs::OpenOptions::new()
                .read(true)
                .open(&path)
                .map_err(|err| {
                    if err.kind() == std::io::ErrorKind::NotFound {
                        EntryReadError::Missing
                    } else {
                        EntryReadError::Io
                    }
                })?;
            let meta = file.metadata().map_err(|_| EntryReadError::Io)?;
            if !meta.is_file() || meta.len() != size {
                return Err(EntryReadError::Unsafe);
            }
            let read_len = if header_only {
                CACHE_HEADER_LEN
            } else {
                size as usize
            };
            let mut data = vec![0u8; read_len];
            file.read_exact(&mut data).map_err(|_| EntryReadError::Io)?;
            Ok(EntryRead {
                data,
                full_size: size,
                mtime: meta.modified().unwrap_or(UNIX_EPOCH),
            })
        }

        pub fn write_atomic(&self, name: &str, bytes: &[u8]) -> std::io::Result<()> {
            let pid = std::process::id();
            for _ in 0..8 {
                let seq = TEMP_COUNTER.fetch_add(1, Ordering::Relaxed);
                let nanos = SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .map(|d| d.as_nanos())
                    .unwrap_or(0);
                let tmp_path = self
                    .entries
                    .join(format!(".tmp-{pid:x}-{seq:x}-{:x}", nanos as u64));
                let mut file = match std::fs::OpenOptions::new()
                    .write(true)
                    .create_new(true)
                    .open(&tmp_path)
                {
                    Ok(file) => file,
                    Err(err) if err.kind() == std::io::ErrorKind::AlreadyExists => continue,
                    Err(err) => return Err(err),
                };
                let write_result = (|| -> std::io::Result<()> {
                    file.write_all(bytes)?;
                    file.sync_all()?;
                    Ok(())
                })();
                drop(file);
                if let Err(err) = write_result {
                    let _ = std::fs::remove_file(&tmp_path);
                    return Err(err);
                }
                let final_path = self.entries.join(name);
                if let Err(err) = std::fs::rename(&tmp_path, &final_path) {
                    let _ = std::fs::remove_file(&tmp_path);
                    return Err(err);
                }
                return Ok(());
            }
            Err(std::io::Error::new(
                std::io::ErrorKind::AlreadyExists,
                "temp name collision",
            ))
        }

        pub fn remove(&self, name: &str) -> std::io::Result<()> {
            let path = self.entries.join(name);
            match std::fs::remove_file(&path) {
                Ok(()) => Ok(()),
                Err(err) if err.kind() == std::io::ErrorKind::NotFound => Ok(()),
                Err(err) => {
                    // Only remove a directory if it is empty.
                    if path.is_dir() {
                        std::fs::remove_dir(&path)
                    } else {
                        Err(err)
                    }
                }
            }
        }

        pub fn set_mtime(&self, name: &str, time: SystemTime) -> std::io::Result<()> {
            let path = self.entries.join(name);
            let file = std::fs::OpenOptions::new().write(true).open(&path)?;
            file.set_modified(time)
        }

        pub fn clear_names(&self) -> std::io::Result<(u64, u64)> {
            let names = self.list_cache_names()?;
            let mut bytes = 0u64;
            let mut count = 0u64;
            for name in names {
                let path = self.entries.join(&name);
                let size = std::fs::symlink_metadata(&path)
                    .ok()
                    .filter(|m| m.is_file())
                    .map(|m| m.len())
                    .unwrap_or(0);
                if self.remove(&name).is_ok() {
                    bytes = bytes.saturating_add(size);
                    count += 1;
                }
            }
            Ok((bytes, count))
        }

        pub fn cleanup_stale_temps(&self, now: SystemTime) -> (u64, u64) {
            let Ok(names) = self.list_cache_names() else {
                return (0, 0);
            };
            let mut bytes = 0u64;
            let mut count = 0u64;
            for name in names {
                if !is_temp_name(&name) {
                    continue;
                }
                let path = self.entries.join(&name);
                let Ok(meta) = std::fs::symlink_metadata(&path) else {
                    continue;
                };
                let Ok(mtime) = meta.modified() else {
                    continue;
                };
                let stale = now
                    .duration_since(mtime)
                    .map(|age| age >= Duration::from_secs(TEMP_STALE_SECS))
                    .unwrap_or(false);
                if stale && self.remove(&name).is_ok() {
                    if meta.is_file() {
                        bytes = bytes.saturating_add(meta.len());
                    }
                    count += 1;
                }
            }
            (bytes, count)
        }
    }
}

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
        self.backend.is_some() && self.max_bytes > 0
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

    /// Re-scan only the helper's own entries directory. Work is bounded by
    /// `max_entries` and `full_checks`; invalid, unsafe and expired entries
    /// are unlinked without following symlinks.
    fn reconcile(&mut self, now: SystemTime, max_entries: usize, full_checks: &mut usize) {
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
        let mut new_inventory = HashMap::new();
        let mut new_used = 0u64;
        let total_names = names.len();
        let start = if total_names == 0 {
            0
        } else {
            self.scan_cursor % total_names
        };
        let to_process = max_entries.min(total_names);
        let mut processed_keys: HashSet<[u8; 32]> = HashSet::new();
        let old_inventory = &self.inventory;
        for offset in 0..to_process {
            let name = &names[(start + offset) % total_names];
            if is_temp_name(&name) {
                continue;
            }
            let Some(key) = parse_entry_name(name) else {
                continue;
            };
            processed_keys.insert(key);
            let mut header_result: Option<(CacheHeader, u64, SystemTime)> = None;
            let mut remove_reason = false;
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
                    Err(_) => remove_reason = true,
                }
            } else if let Some(old) = old_inventory.get(&key) {
                match backend.stat_existing(&name) {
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
                }
            } else {
                match backend.read_exact_entry(&name, true) {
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
                    Err(_) => remove_reason = true,
                }
            }
            if remove_reason {
                let _ = backend.remove(name);
                self.errors = self.errors.saturating_add(1);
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
        self.inventory = new_inventory;
        self.used_bytes = new_used;
        self.scan_cursor = if total_names == 0 {
            0
        } else {
            (start + to_process) % total_names
        };
        let _ = backend.cleanup_stale_temps(now);
    }

    fn evict_to_budget(&mut self) {
        if self.used_bytes <= self.max_bytes {
            return;
        }
        while self.used_bytes > self.max_bytes {
            let Some(backend) = self.backend.as_ref() else {
                return;
            };
            let victim = self
                .inventory
                .iter()
                .min_by(|(ka, a), (kb, b)| a.mtime.cmp(&b.mtime).then_with(|| ka.cmp(kb)))
                .map(|(key, meta)| (*key, *meta));
            let Some((key, meta)) = victim else {
                self.used_bytes = 0;
                return;
            };
            let name = key_to_name(&key);
            match backend.remove(&name) {
                Ok(()) => {
                    self.inventory.remove(&key);
                    self.used_bytes = self.used_bytes.saturating_sub(meta.size);
                    self.evictions = self.evictions.saturating_add(1);
                }
                Err(_) => {
                    self.inventory.remove(&key);
                    self.used_bytes = self.used_bytes.saturating_sub(meta.size);
                    self.errors = self.errors.saturating_add(1);
                }
            }
        }
    }

    fn lookup(&mut self, key: &[u8; 32], identity: &SourceIdentity) -> Option<CachedThumbnail> {
        if self.backend.is_none() || self.max_bytes == 0 {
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
            Err(_) => {
                let _ = self.backend.as_ref().unwrap().remove(&name);
                self.inventory_remove(key);
                self.errors = self.errors.saturating_add(1);
                self.misses = self.misses.saturating_add(1);
                self.ops_since_maint = self.ops_since_maint.saturating_add(1);
                return None;
            }
        };
        let (header, payload) = match validate_full(&read.data, Some(key), Some(identity)) {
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
        if self
            .backend
            .as_ref()
            .unwrap()
            .set_mtime(&name, now)
            .is_err()
        {
            self.errors = self.errors.saturating_add(1);
        }
        self.inventory_put(
            *key,
            EntryMeta {
                size: read.full_size,
                mtime: now,
                created_unix_secs: header.created_unix_secs,
            },
        );
        self.hits = self.hits.saturating_add(1);
        self.ops_since_maint = self.ops_since_maint.saturating_add(1);
        Some(CachedThumbnail {
            format: header.format,
            width: header.width,
            height: header.height,
            data: payload.to_vec(),
            sha256: header.payload_sha256,
        })
    }

    fn store(
        &mut self,
        key: &[u8; 32],
        identity: &SourceIdentity,
        format: ThumbFormat,
        width: u16,
        height: u16,
        payload: &[u8],
    ) -> bool {
        if self.backend.is_none() || self.max_bytes == 0 {
            return false;
        }
        let total_size = (CACHE_HEADER_LEN + payload.len()) as u64;
        if payload.is_empty()
            || payload.len() > MAX_THUMB_BYTES
            || total_size > self.max_bytes
            || !matches!(format, ThumbFormat::Jpeg | ThumbFormat::Png)
            || width == 0
            || height == 0
            || width > MAX_MAX_SIDE
            || height > MAX_MAX_SIDE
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
        let bytes = build_entry(format, width, height, created, identity, key, payload);
        let name = key_to_name(key);
        if self
            .backend
            .as_ref()
            .unwrap()
            .write_atomic(&name, &bytes)
            .is_err()
        {
            self.errors = self.errors.saturating_add(1);
            return false;
        }
        // Use the cache clock for the initial LRU timestamp so tests and
        // maintenance observe one consistent time base.
        let _ = self.backend.as_ref().unwrap().set_mtime(&name, now);
        self.writes = self.writes.saturating_add(1);
        self.inventory_put(
            *key,
            EntryMeta {
                size: bytes.len() as u64,
                mtime: now,
                created_unix_secs: created,
            },
        );
        // Reconcile cheaply against other processes, then enforce LRU.
        let mut no_full = 0usize;
        self.reconcile(now, MAX_RECONCILE_ENTRIES, &mut no_full);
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
        let backend = match backend::Backend::open(&base) {
            Ok(backend) => Some(backend),
            Err(_) => None,
        };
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
            inner.reconcile(now, MAX_RECONCILE_ENTRIES, &mut full_checks);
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
            .store(key, identity, format, width, height, payload)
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
                inner.inventory.clear();
                inner.used_bytes = 0;
                inner.ops_since_maint = 0;
                result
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
        inner.reconcile(now, 2048, &mut full_checks);
        inner.evict_to_budget();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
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
}

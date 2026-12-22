//! Unix/Linux cache backend using directory-relative `*at` syscalls only.

use super::*;
use std::ffi::{CStr, CString};
use std::io::{Read, Write};
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd, RawFd};
use std::os::unix::ffi::OsStrExt;
use std::path::Path;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

pub struct Backend {
    root: OwnedFd,
    entries: OwnedFd,
}

static TEMP_COUNTER: AtomicU64 = AtomicU64::new(1);

fn last_errno() -> i32 {
    std::io::Error::last_os_error().raw_os_error().unwrap_or(0)
}

#[cfg(any(target_os = "linux", target_os = "android"))]
fn clear_errno() {
    // SAFETY: __errno_location returns the thread-local errno pointer.
    unsafe { *libc::__errno_location() = 0 };
}

#[cfg(any(
    target_os = "macos",
    target_os = "ios",
    target_os = "freebsd",
    target_os = "netbsd",
    target_os = "openbsd",
    target_os = "dragonfly"
))]
fn clear_errno() {
    // SAFETY: __error returns the thread-local errno pointer.
    unsafe { *libc::__error() = 0 };
}

#[cfg(not(any(
    target_os = "linux",
    target_os = "android",
    target_os = "macos",
    target_os = "ios",
    target_os = "freebsd",
    target_os = "netbsd",
    target_os = "openbsd",
    target_os = "dragonfly"
)))]
fn clear_errno() {}

fn cstring_path(path: &Path) -> std::io::Result<CString> {
    CString::new(path.as_os_str().as_bytes())
        .map_err(|_| std::io::Error::new(std::io::ErrorKind::InvalidInput, "NUL in path"))
}

fn stat_fd(fd: RawFd) -> std::io::Result<libc::stat> {
    let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
    loop {
        // SAFETY: fstat initializes the supplied stat structure on success.
        let rc = unsafe { libc::fstat(fd, st.as_mut_ptr()) };
        if rc == 0 {
            // SAFETY: rc == 0.
            return Ok(unsafe { st.assume_init() });
        }
        let err = std::io::Error::last_os_error();
        if err.raw_os_error() == Some(libc::EINTR) {
            continue;
        }
        return Err(err);
    }
}

fn stat_at(dir: RawFd, name: &CStr) -> Result<libc::stat, i32> {
    let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
    loop {
        // SAFETY: fstatat writes st and reads name.
        let rc = unsafe {
            libc::fstatat(
                dir,
                name.as_ptr(),
                st.as_mut_ptr(),
                libc::AT_SYMLINK_NOFOLLOW,
            )
        };
        if rc == 0 {
            // SAFETY: rc == 0.
            return Ok(unsafe { st.assume_init() });
        }
        let errno = last_errno();
        if errno == libc::EINTR {
            continue;
        }
        return Err(errno);
    }
}

fn openat_retry(
    dir: RawFd,
    name: &CStr,
    flags: i32,
    mode: libc::mode_t,
) -> Result<OwnedFd, i32> {
    loop {
        // SAFETY: dir/name are valid for this call; mode is only used with O_CREAT.
        let fd = unsafe { libc::openat(dir, name.as_ptr(), flags, mode as libc::c_uint) };
        if fd >= 0 {
            // SAFETY: fd is newly returned and exclusively owned.
            return Ok(unsafe { OwnedFd::from_raw_fd(fd) });
        }
        let errno = last_errno();
        if errno == libc::EINTR {
            continue;
        }
        return Err(errno);
    }
}

fn stat_mtime(st: &libc::stat) -> SystemTime {
    let sec = st.st_mtime as i64;
    let nsec = (st.st_mtime_nsec as i64).clamp(0, 999_999_999) as u32;
    if sec >= 0 {
        UNIX_EPOCH
            .checked_add(Duration::new(sec as u64, nsec))
            .unwrap_or(UNIX_EPOCH)
    } else if nsec == 0 {
        UNIX_EPOCH
            .checked_sub(Duration::new(sec.unsigned_abs(), 0))
            .unwrap_or(UNIX_EPOCH)
    } else {
        // timespec tv_sec is rounded toward negative infinity: -1.5s is
        // stored as sec=-2, nsec=500ms, so the magnitude is (|sec|-1, 1e9-nsec).
        let magnitude_secs = sec.unsigned_abs().saturating_sub(1);
        let magnitude_nanos = 1_000_000_000u32 - nsec;
        UNIX_EPOCH
            .checked_sub(Duration::new(magnitude_secs, magnitude_nanos))
            .unwrap_or(UNIX_EPOCH)
    }
}

fn timespec_parts(time: SystemTime) -> (i64, i64) {
    match time.duration_since(UNIX_EPOCH) {
        Ok(d) => (d.as_secs() as i64, d.subsec_nanos() as i64),
        Err(err) => {
            let d = err.duration();
            let secs = d.as_secs() as i64;
            let nanos = d.subsec_nanos() as i64;
            if nanos == 0 {
                (-secs, 0)
            } else {
                (-(secs + 1), 1_000_000_000 - nanos)
            }
        }
    }
}

fn safe_dir_mode(mode: libc::mode_t) -> bool {
    // Only owner bits (plus optional setgid inherited from the parent) are
    // allowed; group/other read, write or execute bits are rejected.
    (mode & 0o077) == 0
}

fn validate_dir_fd(fd: RawFd, newly_created: bool) -> std::io::Result<()> {
    if newly_created {
        // Make our own directory exactly 0700 even under a restrictive umask.
        loop {
            // SAFETY: fd is an open directory we just created.
            let rc = unsafe { libc::fchmod(fd, 0o700) };
            if rc == 0 {
                break;
            }
            let err = std::io::Error::last_os_error();
            if err.raw_os_error() == Some(libc::EINTR) {
                continue;
            }
            return Err(err);
        }
    }
    let st = stat_fd(fd)?;
    if (st.st_mode & libc::S_IFMT) != libc::S_IFDIR
        || st.st_uid != unsafe { libc::geteuid() }
        || !safe_dir_mode(st.st_mode)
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
    let mut tried_create = false;
    let owned = loop {
        // SAFETY: cbase is a valid C string.
        let fd = unsafe { libc::open(cbase.as_ptr(), flags) };
        if fd >= 0 {
            // SAFETY: fd is newly owned.
            break unsafe { OwnedFd::from_raw_fd(fd) };
        }
        let errno = last_errno();
        if errno == libc::EINTR {
            continue;
        }
        if errno == libc::ENOENT && !tried_create {
            tried_create = true;
            std::fs::create_dir_all(base)?;
            continue;
        }
        return Err(std::io::Error::from_raw_os_error(errno));
    };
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
    for attempt in 0..2 {
        let created = loop {
            // SAFETY: mkdirat takes a valid parent fd and C string.
            let rc = unsafe { libc::mkdirat(parent, name.as_ptr(), 0o700) };
            if rc == 0 {
                break true;
            }
            let errno = last_errno();
            if errno == libc::EINTR {
                continue;
            }
            if errno == libc::EEXIST {
                break false;
            }
            return Err(std::io::Error::from_raw_os_error(errno));
        };
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC;
        let owned = openat_retry(parent, name, flags, 0)
            .map_err(std::io::Error::from_raw_os_error)?;
        match validate_dir_fd(owned.as_raw_fd(), created) {
            Ok(()) => return Ok(owned),
            Err(err) if !created && attempt == 0 => {
                // Another process may have just called mkdirat and not yet
                // finished its fchmod(0700). Allow one retry for that race.
                drop(owned);
                std::thread::sleep(Duration::from_millis(1));
                let _ = err;
            }
            Err(err) => return Err(err),
        }
    }
    Err(std::io::Error::new(
        std::io::ErrorKind::PermissionDenied,
        "unsafe cache directory owner/mode/type",
    ))
}

pub(super) fn classify_open_errno(errno: i32) -> EntryReadError {
    match errno {
        libc::ENOENT | libc::ENOTDIR => EntryReadError::Missing,
        libc::ELOOP | libc::EACCES | libc::EPERM => EntryReadError::Unsafe,
        // Transient resource/I/O errors must never cause a valid cache entry
        // to be unlinked. EINTR is retried before classification.
        _ => EntryReadError::Io,
    }
}

fn open_entry_fd(entries_fd: RawFd, name: &str) -> Result<OwnedFd, EntryReadError> {
    let cname = CString::new(name).map_err(|_| EntryReadError::Unsafe)?;
    let flags = libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK;
    let owned = openat_retry(entries_fd, &cname, flags, 0).map_err(classify_open_errno)?;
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
        let base_fd = open_base(base)?;
        let look = open_or_create_child(base_fd.as_raw_fd(), &CString::new("linux-file-look").unwrap())?;
        let thumbs = open_or_create_child(look.as_raw_fd(), &CString::new("thumbs").unwrap())?;
        let root = open_or_create_child(thumbs.as_raw_fd(), &CString::new("v1").unwrap())?;
        let entries = open_or_create_child(root.as_raw_fd(), &CString::new("entries").unwrap())?;
        Ok(Self { root, entries })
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
                || !safe_dir_mode(st.st_mode)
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
            && safe_dir_mode(at_path.st_mode)
            && at_path.st_dev == entries_st.st_dev
            && at_path.st_ino == entries_st.st_ino
    }

    pub fn list_cache_names(&self) -> std::io::Result<Vec<String>> {
        // Open an independent open file description for ".". dup() would share
        // the directory offset with self.entries (permanently leaving it at
        // EOF after the first scan) and drop FD_CLOEXEC.
        let dot = CString::new(".").unwrap();
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
        let dir_fd = openat_retry(self.entries.as_raw_fd(), &dot, flags, 0)
            .map_err(std::io::Error::from_raw_os_error)?;
        let raw_fd = dir_fd.into_raw_fd();
        // SAFETY: raw_fd is a valid directory fd and fdopendir takes ownership.
        let dir = unsafe { libc::fdopendir(raw_fd) };
        if dir.is_null() {
            let err = std::io::Error::last_os_error();
            // SAFETY: fdopendir failed, so raw_fd is still ours.
            unsafe { libc::close(raw_fd) };
            return Err(err);
        }
        let mut names = Vec::new();
        loop {
            clear_errno();
            // SAFETY: dir is valid; readdir returns a pointer valid until
            // the next call and we copy the name immediately.
            let entry = unsafe { libc::readdir(dir) };
            if entry.is_null() {
                let errno = last_errno();
                if errno != 0 {
                    // SAFETY: dir owns raw_fd and is no longer used.
                    unsafe { libc::closedir(dir) };
                    return Err(std::io::Error::from_raw_os_error(errno));
                }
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
        // SAFETY: dir owns raw_fd and is no longer used.
        unsafe { libc::closedir(dir) };
        names.sort();
        Ok(names)
    }

    pub fn stat_existing(&self, name: &str) -> EntryStat {
        let cname = match CString::new(name) {
            Ok(n) => n,
            Err(_) => return EntryStat::Unsafe,
        };
        let st = match stat_at(self.entries.as_raw_fd(), &cname) {
            Ok(st) => st,
            Err(libc::ENOENT) | Err(libc::ENOTDIR) => return EntryStat::Missing,
            Err(libc::EACCES) | Err(libc::EPERM) | Err(libc::ELOOP) => return EntryStat::Unsafe,
            Err(_) => return EntryStat::Io,
        };
        if (st.st_mode & libc::S_IFMT) == libc::S_IFREG
            && st.st_uid == unsafe { libc::geteuid() }
            && (st.st_mode & 0o7777) == 0o600
            && st.st_size >= CACHE_HEADER_LEN as i64
            && st.st_size <= MAX_CACHE_ENTRY_BYTES as i64
        {
            EntryStat::Ok {
                size: st.st_size as u64,
                mtime: stat_mtime(&st),
            }
        } else {
            EntryStat::Unsafe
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
            file,
        })
    }

    pub fn write_atomic(
        &self,
        name: &str,
        bytes: &[u8],
        mtime: SystemTime,
    ) -> std::io::Result<()> {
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
            let owned = match openat_retry(self.entries.as_raw_fd(), &ctmp, flags, 0o600) {
                Ok(owned) => owned,
                Err(libc::EEXIST) | Err(libc::EINTR) => continue,
                Err(errno) => {
                    last_error = Some(std::io::Error::from_raw_os_error(errno));
                    break;
                }
            };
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
                file.set_modified(mtime)?;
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
            let renamed = loop {
                let rc = unsafe {
                    libc::renameat(
                        self.entries.as_raw_fd(),
                        ctmp.as_ptr(),
                        self.entries.as_raw_fd(),
                        final_name.as_ptr(),
                    )
                };
                if rc == 0 {
                    break true;
                }
                let err = std::io::Error::last_os_error();
                if err.raw_os_error() == Some(libc::EINTR) {
                    continue;
                }
                last_error = Some(err);
                break false;
            };
            if !renamed {
                // SAFETY: cleanup our temp name after failed rename.
                unsafe { libc::unlinkat(self.entries.as_raw_fd(), ctmp.as_ptr(), 0) };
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
        let rc = loop {
            // unlinkat never follows a symlink.
            // SAFETY: entries fd and cname valid.
            let rc = unsafe { libc::unlinkat(self.entries.as_raw_fd(), cname.as_ptr(), 0) };
            if rc == 0 {
                return Ok(());
            }
            let err = std::io::Error::last_os_error();
            if err.raw_os_error() == Some(libc::EINTR) {
                continue;
            }
            break err;
        };
        match rc.raw_os_error() {
            Some(libc::ENOENT) => Ok(()),
            Some(libc::EISDIR) | Some(libc::EPERM) => {
                // A directory squatting at a cache name: remove only if
                // empty, never recursively.
                loop {
                    // SAFETY: same name, AT_REMOVEDIR prevents following links.
                    let rc2 = unsafe {
                        libc::unlinkat(
                            self.entries.as_raw_fd(),
                            cname.as_ptr(),
                            libc::AT_REMOVEDIR,
                        )
                    };
                    if rc2 == 0 {
                        return Ok(());
                    }
                    let err2 = std::io::Error::last_os_error();
                    if err2.raw_os_error() == Some(libc::EINTR) {
                        continue;
                    }
                    if err2.raw_os_error() == Some(libc::ENOENT) {
                        return Ok(());
                    }
                    return Err(err2);
                }
            }
            _ => Err(rc),
        }
    }

    pub fn set_mtime(
        &self,
        _name: &str,
        entry: &EntryRead,
        time: SystemTime,
    ) -> std::io::Result<()> {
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
        loop {
            // SAFETY: entry.file is our validated regular-file descriptor.
            let rc = unsafe { libc::futimens(entry.file.as_raw_fd(), times.as_ptr()) };
            if rc == 0 {
                return Ok(());
            }
            let err = std::io::Error::last_os_error();
            if err.raw_os_error() == Some(libc::EINTR) {
                continue;
            }
            return Err(err);
        }
    }

    fn raw_object_size(entries_fd: RawFd, name: &str) -> u64 {
        let Ok(cname) = CString::new(name) else {
            return 0;
        };
        let Ok(st) = stat_at(entries_fd, &cname) else {
            return 0;
        };
        if (st.st_mode & libc::S_IFMT) == libc::S_IFREG && st.st_size > 0 {
            st.st_size as u64
        } else {
            0
        }
    }

    pub fn clear_names(&self) -> std::io::Result<ClearResult> {
        let names = self.list_cache_names()?;
        let mut result = ClearResult {
            removed_bytes: 0,
            removed_entries: 0,
            removed_keys: Vec::new(),
            failed: 0,
        };
        for name in names {
            let size = Self::raw_object_size(self.entries.as_raw_fd(), &name);
            if self.remove(&name).is_ok() {
                result.removed_bytes = result.removed_bytes.saturating_add(size);
                result.removed_entries = result.removed_entries.saturating_add(1);
                if let Some(key) = parse_entry_name(&name) {
                    result.removed_keys.push(key);
                }
            } else {
                result.failed = result.failed.saturating_add(1);
            }
        }
        // SAFETY: best-effort directory fsync on our opened entries fd.
        unsafe { libc::fsync(self.entries.as_raw_fd()) };
        Ok(result)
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

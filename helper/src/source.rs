//! Read-only source opening, canonical POSIX path validation and identity
//! verification.
//!
//! The production implementation uses Linux `open(2)` with
//! `O_RDONLY|O_NOFOLLOW|O_CLOEXEC|O_NONBLOCK`, `lstat` and `fstat`. A small
//! `std::fs` fallback exists only so the unit test suite also builds on
//! Windows development hosts.

use crate::protocol::Status;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SourceIdentity {
    pub dev: u64,
    pub ino: u64,
    pub size: u64,
    pub mtime_ns: i64,
    pub ctime_ns: i64,
}

impl SourceIdentity {
    /// POSIX/Go-style floor of the nanosecond timestamp to whole seconds.
    pub fn mtime_secs_floor(&self) -> i64 {
        self.mtime_ns.div_euclid(1_000_000_000)
    }
}

/// Validate the v1 canonical absolute POSIX path rules and UTF-8.
///
/// The returned string contains no NUL bytes and is guaranteed to be
/// `path.Clean`-stable: `/` or `/component[/component...]` with no empty,
/// `.` or `..` components and no trailing slash.
pub fn validate_path_bytes(bytes: &[u8]) -> Option<&str> {
    if bytes.is_empty() || bytes[0] != b'/' || bytes.contains(&0) {
        return None;
    }
    let text = std::str::from_utf8(bytes).ok()?;
    if text == "/" {
        return Some(text);
    }
    if text.ends_with('/') {
        return None;
    }
    for component in text[1..].split('/') {
        if component.is_empty() || component == "." || component == ".." {
            return None;
        }
    }
    Some(text)
}

pub fn is_root_user() -> bool {
    #[cfg(unix)]
    {
        // Reject both the real and effective root identities. Checking only
        // geteuid() would let a setuid-root helper (or a process with
        // euid != 0 but uid == 0) pass the non-root guard.
        // SAFETY: getuid/geteuid have no preconditions and do not touch memory.
        unsafe { libc::geteuid() == 0 || libc::getuid() == 0 }
    }
    #[cfg(not(unix))]
    {
        false
    }
}

pub fn current_effective_uid() -> u32 {
    #[cfg(unix)]
    {
        // SAFETY: geteuid has no preconditions.
        unsafe { libc::geteuid() as u32 }
    }
    #[cfg(not(unix))]
    {
        1000
    }
}

pub struct OpenSource {
    file: std::fs::File,
    #[cfg(unix)]
    path: std::ffi::CString,
    #[cfg(not(unix))]
    path: std::path::PathBuf,
    pub identity: SourceIdentity,
}

impl OpenSource {
    pub fn size(&self) -> u64 {
        self.identity.size
    }

    /// Re-stat the held file descriptor and the path without following a
    /// final symlink. Any disappearance, replacement or metadata change is
    /// reported as not unchanged (callers map this to `source_changed`).
    pub fn is_unchanged(&self) -> bool {
        #[cfg(unix)]
        {
            let opened = fstat_fd(&self.file);
            let Ok(opened) = opened else {
                return false;
            };
            if opened != self.identity {
                return false;
            }
            matches!(lstat_path(&self.path), Ok(path_ident) if path_ident == self.identity)
        }
        #[cfg(not(unix))]
        {
            let opened = match std::fs::metadata(&self.path) {
                Ok(meta) => identity_from_metadata(&meta),
                Err(_) => return false,
            };
            if opened != self.identity {
                return false;
            }
            match std::fs::symlink_metadata(&self.path) {
                Ok(meta) if meta.file_type().is_file() => {
                    identity_from_metadata(&meta) == self.identity
                }
                _ => false,
            }
        }
    }

    /// Read the complete regular file with a hard byte ceiling, checking the
    /// callback (cancel/timeout) between small chunks. The listing size is
    /// never trusted for allocation or for the read bound.
    pub fn read_bounded(
        &mut self,
        max_bytes: u64,
        mut check: impl FnMut() -> Result<(), Status>,
    ) -> Result<Vec<u8>, Status> {
        let max_bytes = max_bytes.min(crate::protocol::MAX_IMAGE_SOURCE_BYTES as u64);
        if self.identity.size > max_bytes {
            return Err(Status::TooLarge);
        }
        let initial = self.identity;
        let expected = usize::try_from(initial.size.min(max_bytes)).unwrap_or(0);
        // Allocate exact size once instead of doubling a Vec plus a 64 KiB
        // scratch chunk on every read.
        let mut out = vec![0u8; expected];
        let mut filled = 0usize;
        while filled < expected {
            check()?;
            let end = (filled + 64 * 1024).min(expected);
            match std::io::Read::read(&mut self.file, &mut out[filled..end]) {
                Ok(0) => return Err(Status::SourceChanged),
                Ok(n) => filled += n,
                Err(err) if err.kind() == std::io::ErrorKind::Interrupted => continue,
                Err(_) => {
                    if !self.is_unchanged() {
                        return Err(Status::SourceChanged);
                    }
                    return Err(Status::IoError);
                }
            }
        }
        check()?;
        // Probe one trailing byte to detect files that grew past their opened
        // stat size while being read.
        let mut probe = [0u8; 1];
        loop {
            match std::io::Read::read(&mut self.file, &mut probe) {
                Ok(0) => break,
                Ok(_) => {
                    if !self.is_unchanged() {
                        return Err(Status::SourceChanged);
                    }
                    if (expected as u64).saturating_add(1) > max_bytes {
                        return Err(Status::TooLarge);
                    }
                    return Err(Status::SourceChanged);
                }
                Err(err) if err.kind() == std::io::ErrorKind::Interrupted => continue,
                Err(_) => {
                    if !self.is_unchanged() {
                        return Err(Status::SourceChanged);
                    }
                    return Err(Status::IoError);
                }
            }
        }
        check()?;
        Ok(out)
    }

    /// Read exactly `dst.len()` bytes directly into the caller's buffer,
    /// polling cancellation between 64 KiB chunks.
    pub fn read_exact_into(
        &mut self,
        dst: &mut [u8],
        mut check: impl FnMut() -> Result<(), Status>,
    ) -> Result<(), Status> {
        let len = dst.len();
        if len as u64 > self.identity.size {
            return Err(Status::SourceChanged);
        }
        let mut filled = 0usize;
        while filled < len {
            check()?;
            let end = (filled + 64 * 1024).min(len);
            match std::io::Read::read(&mut self.file, &mut dst[filled..end]) {
                Ok(0) => return Err(Status::SourceChanged),
                Ok(n) => filled += n,
                Err(err) if err.kind() == std::io::ErrorKind::Interrupted => continue,
                Err(_) => {
                    if !self.is_unchanged() {
                        return Err(Status::SourceChanged);
                    }
                    return Err(Status::IoError);
                }
            }
        }
        check()?;
        Ok(())
    }

    /// Read an exact prefix of at most the opened file's verified size,
    /// polling cancellation between small chunks. A short read means the file
    /// no longer matches the opened identity and yields `source_changed`.
    pub fn read_prefix_exact(
        &mut self,
        len: usize,
        check: impl FnMut() -> Result<(), Status>,
    ) -> Result<Vec<u8>, Status> {
        if len as u64 > self.identity.size {
            return Err(Status::SourceChanged);
        }
        let mut out = vec![0u8; len];
        self.read_exact_into(&mut out, check)?;
        Ok(out)
    }

    /// Seek the already-verified regular file to an absolute offset within
    /// its opened size. Used only by the sequential stream reader.
    pub fn seek_to(
        &mut self,
        offset: u64,
        mut check: impl FnMut() -> Result<(), Status>,
    ) -> Result<(), Status> {
        if offset > self.identity.size {
            return Err(Status::SourceChanged);
        }
        check()?;
        use std::io::Seek;
        match self.file.seek(std::io::SeekFrom::Start(offset)) {
            Ok(pos) if pos == offset => Ok(()),
            _ => {
                if !self.is_unchanged() {
                    Err(Status::SourceChanged)
                } else {
                    Err(Status::IoError)
                }
            }
        }
    }
}

#[cfg(unix)]
fn identity_from_stat(st: &libc::stat) -> SourceIdentity {
    fn timespec_to_ns(sec: i64, nsec: i64) -> i64 {
        // Compute in i128 so extreme timestamps saturate cleanly instead of
        // overflowing (or panicking in debug builds) after 2262.
        let total = i128::from(sec) * 1_000_000_000i128 + i128::from(nsec);
        total.clamp(i128::from(i64::MIN), i128::from(i64::MAX)) as i64
    }
    let mtime_ns = timespec_to_ns(st.st_mtime, st.st_mtime_nsec);
    let ctime_ns = timespec_to_ns(st.st_ctime, st.st_ctime_nsec);
    SourceIdentity {
        dev: st.st_dev,
        ino: st.st_ino,
        size: st.st_size.max(0) as u64,
        mtime_ns,
        ctime_ns,
    }
}

#[cfg(unix)]
fn fstat_fd(file: &std::fs::File) -> Result<SourceIdentity, Status> {
    use std::os::fd::AsRawFd;
    let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
    loop {
        // SAFETY: fstat writes one stat structure to the supplied pointer.
        let rc = unsafe { libc::fstat(file.as_raw_fd(), st.as_mut_ptr()) };
        if rc == 0 {
            break;
        }
        let err = std::io::Error::last_os_error();
        if err.raw_os_error() == Some(libc::EINTR) {
            continue;
        }
        return Err(Status::IoError);
    }
    // SAFETY: rc == 0 means fstat initialized the structure.
    let st = unsafe { st.assume_init() };
    if (st.st_mode & libc::S_IFMT) != libc::S_IFREG {
        return Err(Status::NotRegular);
    }
    Ok(identity_from_stat(&st))
}

#[cfg(unix)]
fn lstat_path(path: &std::ffi::CString) -> Result<SourceIdentity, Status> {
    let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
    loop {
        // SAFETY: lstat writes one stat structure and reads the NUL-terminated path.
        let rc = unsafe { libc::lstat(path.as_ptr(), st.as_mut_ptr()) };
        if rc == 0 {
            break;
        }
        let err = std::io::Error::last_os_error();
        let errno = err.raw_os_error().unwrap_or(0);
        if errno == libc::EINTR {
            continue;
        }
        return Err(map_stat_errno(errno));
    }
    // SAFETY: rc == 0 means lstat initialized the structure.
    let st = unsafe { st.assume_init() };
    let kind = st.st_mode & libc::S_IFMT;
    if kind != libc::S_IFREG {
        return Err(Status::NotRegular);
    }
    Ok(identity_from_stat(&st))
}

#[cfg(unix)]
fn map_stat_errno(errno: i32) -> Status {
    match errno {
        libc::ENOENT | libc::ENOTDIR => Status::NotFound,
        libc::EACCES | libc::EPERM => Status::IoError,
        _ => Status::IoError,
    }
}

#[cfg(unix)]
fn map_open_errno(errno: i32) -> Status {
    match errno {
        libc::ENOENT | libc::ENOTDIR => Status::NotFound,
        libc::ELOOP | libc::EMLINK | libc::EISDIR | libc::ENXIO => Status::NotRegular,
        libc::EACCES | libc::EPERM => Status::IoError,
        _ => Status::IoError,
    }
}

#[cfg(not(unix))]
fn host_path_from_posix(path: &str) -> std::path::PathBuf {
    let bytes = path.as_bytes();
    // On Windows test hosts, `/C:/dir/file` maps to `C:\dir\file`. Linux never
    // uses this branch; production paths are passed to the kernel verbatim.
    if bytes.len() >= 4
        && bytes[0] == b'/'
        && bytes[1].is_ascii_alphabetic()
        && bytes[2] == b':'
        && bytes[3] == b'/'
    {
        let drive = bytes[1] as char;
        let rest = path[4..].replace('/', "\\");
        std::path::PathBuf::from(format!("{drive}:\\{rest}"))
    } else {
        std::path::PathBuf::from(path)
    }
}

/// Convert a temporary host path into the canonical POSIX-shaped path used by
/// unit tests on non-Unix development hosts (for example `C:\tmp\x.png`
/// becomes `/C:/tmp/x.png`).
#[cfg(not(unix))]
pub fn host_path_for_test(path: &std::path::Path) -> String {
    let raw = path.to_string_lossy().replace('\\', "/");
    if raw.starts_with('/') {
        raw
    } else {
        format!("/{raw}")
    }
}

#[cfg(not(unix))]
fn identity_from_metadata(meta: &std::fs::Metadata) -> SourceIdentity {
    fn system_time_to_ns(value: std::io::Result<std::time::SystemTime>) -> i64 {
        use std::time::UNIX_EPOCH;
        match value {
            Ok(time) => match time.duration_since(UNIX_EPOCH) {
                Ok(delta) => i64::try_from(delta.as_nanos()).unwrap_or(i64::MAX),
                Err(err) => i64::try_from(err.duration().as_nanos())
                    .ok()
                    .and_then(|v| v.checked_neg())
                    .unwrap_or(i64::MIN),
            },
            Err(_) => 0,
        }
    }
    let modified = system_time_to_ns(meta.modified());
    let created = system_time_to_ns(meta.created()).max(0);
    SourceIdentity {
        dev: 0,
        ino: 0,
        size: meta.len(),
        mtime_ns: modified,
        ctime_ns: if created == 0 { modified } else { created },
    }
}

#[cfg(not(unix))]
fn metadata_nonfollowing(path: &std::path::Path) -> Result<SourceIdentity, Status> {
    let meta = std::fs::symlink_metadata(path).map_err(|err| match err.kind() {
        std::io::ErrorKind::NotFound => Status::NotFound,
        _ => Status::IoError,
    })?;
    let ft = meta.file_type();
    if ft.is_symlink() || !ft.is_file() {
        return Err(Status::NotRegular);
    }
    Ok(identity_from_metadata(&meta))
}

/// Open a regular source file read-only and verify its identity against the
/// listing metadata carried by the request.
pub fn open_source(
    path: &str,
    request_size: u64,
    request_mtime_secs: i64,
) -> Result<OpenSource, Status> {
    if validate_path_bytes(path.as_bytes()).is_none() {
        return Err(Status::InvalidRequest);
    }
    #[cfg(unix)]
    {
        use std::os::fd::FromRawFd;
        let cpath = std::ffi::CString::new(path.as_bytes()).map_err(|_| Status::InvalidRequest)?;
        let path_ident = lstat_path(&cpath)?;
        let flags =
            libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK | libc::O_NOCTTY;
        let fd = loop {
            // SAFETY: cpath is a valid NUL-terminated string for the duration of
            // the call. Opening does not write to the filesystem.
            let fd = unsafe { libc::open(cpath.as_ptr(), flags) };
            if fd >= 0 {
                break fd;
            }
            let err = std::io::Error::last_os_error();
            let errno = err.raw_os_error().unwrap_or(0);
            if errno == libc::EINTR {
                continue;
            }
            return Err(map_open_errno(errno));
        };
        // SAFETY: fd is freshly returned and exclusively owned here.
        let file = unsafe { std::fs::File::from_raw_fd(fd) };
        let opened_ident = fstat_fd(&file)?;
        if opened_ident != path_ident {
            return Err(Status::SourceChanged);
        }
        if opened_ident.size != request_size
            || opened_ident.mtime_secs_floor() != request_mtime_secs
        {
            return Err(Status::SourceChanged);
        }
        Ok(OpenSource {
            file,
            path: cpath,
            identity: opened_ident,
        })
    }
    #[cfg(not(unix))]
    {
        let host = host_path_from_posix(path);
        let path_ident = metadata_nonfollowing(&host)?;
        let file = std::fs::OpenOptions::new()
            .read(true)
            .open(&host)
            .map_err(|err| match err.kind() {
                std::io::ErrorKind::NotFound => Status::NotFound,
                _ => Status::IoError,
            })?;
        let meta = file.metadata().map_err(|_| Status::IoError)?;
        if !meta.file_type().is_file() {
            return Err(Status::NotRegular);
        }
        let opened_ident = identity_from_metadata(&meta);
        if opened_ident != path_ident {
            return Err(Status::SourceChanged);
        }
        if opened_ident.size != request_size
            || opened_ident.mtime_secs_floor() != request_mtime_secs
        {
            return Err(Status::SourceChanged);
        }
        Ok(OpenSource {
            file,
            path: host,
            identity: opened_ident,
        })
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DirEntryRecord {
    pub name: String,
    pub kind: u8,
    pub size: u64,
    pub mtime_secs: i64,
    pub mtime_nsec: u32,
    pub mode: u32,
}

const DIR_BATCH_SIZE: usize = 128;

fn valid_dir_name(name: &str) -> bool {
    !name.is_empty()
        && name != "."
        && name != ".."
        && name.len() <= u16::MAX as usize
        && !name.contains(['/', '\0'])
}

/// Stream directory entries in batches while holding one non-following
/// directory descriptor. Cancellation is checked before every read and after
/// every entry, and dropping the directory guard closes the descriptor even
/// when the callback errors or the caller cancels.
pub fn read_directory(
    path: &str,
    mut check: impl FnMut() -> Result<(), Status>,
    mut emit: impl FnMut(Vec<DirEntryRecord>) -> Result<(), Status>,
) -> Result<(), Status> {
    if validate_path_bytes(path.as_bytes()).is_none() {
        return Err(Status::InvalidRequest);
    }
    check()?;
    #[cfg(unix)]
    {
        use std::ffi::CStr;
        use std::os::fd::FromRawFd;
        struct DirGuard(*mut libc::DIR);
        impl Drop for DirGuard {
            fn drop(&mut self) {
                // SAFETY: guard exclusively owns the DIR returned by fdopendir.
                unsafe {
                    libc::closedir(self.0);
                }
            }
        }
        let cpath = std::ffi::CString::new(path.as_bytes()).map_err(|_| Status::InvalidRequest)?;
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC;
        let fd = loop {
            // SAFETY: cpath is a valid NUL-terminated string and open only
            // observes directory metadata/entries.
            let fd = unsafe { libc::open(cpath.as_ptr(), flags) };
            if fd >= 0 {
                break fd;
            }
            let err = std::io::Error::last_os_error();
            let errno = err.raw_os_error().unwrap_or(0);
            if errno == libc::EINTR {
                continue;
            }
            return Err(match errno {
                libc::ENOENT => Status::NotFound,
                libc::ELOOP => Status::NotRegular,
                libc::ENOTDIR => Status::NotRegular,
                _ => Status::IoError,
            });
        };
        // SAFETY: fdopendir takes ownership of fd on success.
        let dirp = unsafe { libc::fdopendir(fd) };
        if dirp.is_null() {
            // SAFETY: fd was not consumed after fdopendir failed.
            drop(unsafe { std::fs::File::from_raw_fd(fd) });
            return Err(Status::IoError);
        }
        let guard = DirGuard(dirp);
        let stream = guard.0;
        // SAFETY: stream is a valid DIR pointer held by guard.
        let dirfd = unsafe { libc::dirfd(stream) };
        let mut batch: Vec<DirEntryRecord> = Vec::with_capacity(DIR_BATCH_SIZE);
        loop {
            check()?;
            // SAFETY: guard keeps dirp valid; readdir returns a pointer valid
            // until the next readdir on this stream or close.
            let entry = unsafe { libc::readdir(stream) };
            if entry.is_null() {
                break;
            }
            // SAFETY: d_name is NUL-terminated within the dirent structure.
            let name_bytes = unsafe { CStr::from_ptr((*entry).d_name.as_ptr()) }.to_bytes();
            let Ok(name) = std::str::from_utf8(name_bytes) else {
                continue;
            };
            if !valid_dir_name(name) {
                continue;
            }
            let mut st = std::mem::MaybeUninit::<libc::stat>::uninit();
            // SAFETY: (*entry).d_name is already NUL-terminated inside dirent,
            // dirp is held by guard, and fstatat writes one stat structure
            // without following a symlink.
            let rc = unsafe {
                libc::fstatat(
                    dirfd,
                    (*entry).d_name.as_ptr(),
                    st.as_mut_ptr(),
                    libc::AT_SYMLINK_NOFOLLOW,
                )
            };
            if rc != 0 {
                continue;
            }
            // SAFETY: rc == 0 initialized st.
            let st = unsafe { st.assume_init() };
            let file_type = st.st_mode & libc::S_IFMT;
            let kind = if file_type == libc::S_IFREG {
                crate::protocol::DIR_KIND_FILE
            } else if file_type == libc::S_IFDIR {
                crate::protocol::DIR_KIND_DIR
            } else if file_type == libc::S_IFLNK {
                crate::protocol::DIR_KIND_SYMLINK
            } else {
                crate::protocol::DIR_KIND_OTHER
            };
            batch.push(DirEntryRecord {
                name: name.to_owned(),
                kind,
                size: st.st_size.max(0) as u64,
                mtime_secs: st.st_mtime,
                mtime_nsec: st.st_mtime_nsec.max(0) as u32,
                mode: st.st_mode & 0o7777,
            });
            if batch.len() >= DIR_BATCH_SIZE {
                check()?;
                emit(std::mem::replace(
                    &mut batch,
                    Vec::with_capacity(DIR_BATCH_SIZE),
                ))?;
            }
        }
        check()?;
        if !batch.is_empty() {
            emit(batch)?;
        }
        drop(guard);
        Ok(())
    }
    #[cfg(not(unix))]
    {
        let host = host_path_from_posix(path);
        let meta = std::fs::symlink_metadata(&host).map_err(|err| match err.kind() {
            std::io::ErrorKind::NotFound => Status::NotFound,
            _ => Status::IoError,
        })?;
        if meta.file_type().is_symlink() || !meta.is_dir() {
            return Err(Status::NotRegular);
        }
        let reader = std::fs::read_dir(&host).map_err(|_| Status::IoError)?;
        let mut batch = Vec::with_capacity(DIR_BATCH_SIZE);
        for item in reader {
            check()?;
            let Ok(item) = item else { continue };
            let Ok(name) = item.file_name().into_string() else {
                continue;
            };
            if !valid_dir_name(&name) {
                continue;
            }
            let Ok(info) = std::fs::symlink_metadata(item.path()) else {
                continue;
            };
            let kind = if info.file_type().is_symlink() {
                crate::protocol::DIR_KIND_SYMLINK
            } else if info.is_dir() {
                crate::protocol::DIR_KIND_DIR
            } else if info.is_file() {
                crate::protocol::DIR_KIND_FILE
            } else {
                crate::protocol::DIR_KIND_OTHER
            };
            let (mtime_secs, mtime_nsec) = match info.modified() {
                Ok(time) => match time.duration_since(std::time::UNIX_EPOCH) {
                    Ok(delta) => (delta.as_secs() as i64, delta.subsec_nanos()),
                    Err(err) => {
                        let delta = err.duration();
                        if delta.subsec_nanos() == 0 {
                            (-(delta.as_secs() as i64), 0)
                        } else {
                            (
                                -(delta.as_secs() as i64) - 1,
                                1_000_000_000 - delta.subsec_nanos(),
                            )
                        }
                    }
                },
                Err(_) => (0, 0),
            };
            #[cfg(unix)]
            let mode = {
                use std::os::unix::fs::PermissionsExt;
                info.permissions().mode() & 0o7777
            };
            #[cfg(not(unix))]
            let mode = if info.permissions().readonly() {
                0o444
            } else {
                0o644
            };
            batch.push(DirEntryRecord {
                name,
                kind,
                size: info.len(),
                mtime_secs,
                mtime_nsec,
                mode,
            });
            if batch.len() >= DIR_BATCH_SIZE {
                check()?;
                emit(std::mem::replace(
                    &mut batch,
                    Vec::with_capacity(DIR_BATCH_SIZE),
                ))?;
            }
        }
        check()?;
        if !batch.is_empty() {
            emit(batch)?;
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::UNIX_EPOCH;
    use tempfile::tempdir;

    fn host_posix(path: &std::path::Path) -> String {
        #[cfg(unix)]
        {
            path.to_str().unwrap().to_owned()
        }
        #[cfg(not(unix))]
        {
            host_path_for_test(path)
        }
    }

    fn mtime_secs(path: &std::path::Path) -> i64 {
        let modified = std::fs::metadata(path).unwrap().modified().unwrap();
        match modified.duration_since(UNIX_EPOCH) {
            Ok(delta) => delta.as_secs() as i64,
            Err(err) => -(err.duration().as_secs() as i64),
        }
    }

    #[test]
    fn canonical_absolute_posix_path_rules() {
        for valid in [
            "/",
            "/a",
            "/a/b",
            "/a/b.png",
            "/a b/c",
            "/.hidden",
            "/..foo",
            "/a/.../b",
            "/图片/猫.png",
            "/a-b_c.d",
        ] {
            assert_eq!(
                validate_path_bytes(valid.as_bytes()),
                Some(valid),
                "{valid}"
            );
        }
        for invalid in [
            "", "a", "a/b", "//", "//a", "/a/", "/a//b", "/./a", "/a/.", "/a/../b", "/..",
            "/a/b/..", "/a\0b", "/a/b\0",
        ] {
            assert_eq!(validate_path_bytes(invalid.as_bytes()), None, "{invalid:?}");
        }
        assert_eq!(validate_path_bytes(&[b'/', 0xff, b'a']), None);
        assert_eq!(validate_path_bytes(&[0xff]), None);
    }

    #[test]
    fn opens_reads_and_verifies_regular_file() {
        let temp = tempdir().unwrap();
        let path = temp.path().join("source.bin");
        let contents = b"hello-thumbnail-source-data";
        std::fs::write(&path, contents).unwrap();
        let posix = host_posix(&path);
        let size = contents.len() as u64;
        let mtime = mtime_secs(&path);
        let mut source = open_source(&posix, size, mtime).unwrap();
        assert_eq!(source.identity.size, size);
        assert_eq!(source.identity.mtime_secs_floor(), mtime);
        #[cfg(unix)]
        {
            assert_ne!(source.identity.ino, 0);
            assert_ne!(source.identity.dev, 0);
        }
        assert!(source.is_unchanged());
        let data = source.read_bounded(1024, || Ok(())).unwrap();
        assert_eq!(data, contents);
        assert!(source.is_unchanged());
        drop(source);

        // Matching listing metadata is required; any mismatch is source_changed.
        assert_eq!(
            open_source(&posix, size + 1, mtime).err(),
            Some(Status::SourceChanged)
        );
        assert_eq!(
            open_source(&posix, size, mtime + 1).err(),
            Some(Status::SourceChanged)
        );
        assert_eq!(
            open_source(&host_posix(&temp.path().join("missing.bin")), 0, 0).err(),
            Some(Status::NotFound)
        );
        assert_eq!(
            open_source(&host_posix(&temp.path().join("missing-dir/x")), 0, 0).err(),
            Some(Status::NotFound)
        );
        assert_eq!(
            open_source(&host_posix(temp.path()), 0, 0).err(),
            Some(Status::NotRegular)
        );
        assert_eq!(
            open_source("relative/path", 0, 0).err(),
            Some(Status::InvalidRequest)
        );
    }

    #[test]
    fn read_only_source_file_succeeds_and_is_not_modified() {
        let temp = tempdir().unwrap();
        let path = temp.path().join("readonly.png");
        let contents = vec![0x5Au8; 9000];
        std::fs::write(&path, &contents).unwrap();
        let mut perms = std::fs::metadata(&path).unwrap().permissions();
        let original_perms = perms.clone();
        perms.set_readonly(true);
        std::fs::set_permissions(&path, perms).unwrap();
        let before_mtime = mtime_secs(&path);
        let posix = host_posix(&path);
        let mut source = open_source(&posix, contents.len() as u64, before_mtime).unwrap();
        let read = source.read_bounded(10_000, || Ok(())).unwrap();
        assert_eq!(read, contents);
        assert!(source.is_unchanged());
        assert_eq!(mtime_secs(&path), before_mtime);
        assert_eq!(
            std::fs::metadata(&path).unwrap().len(),
            contents.len() as u64
        );
        drop(source);
        std::fs::set_permissions(&path, original_perms).unwrap();
    }

    #[test]
    fn bounded_read_limits_cancel_timeout_and_source_change() {
        let temp = tempdir().unwrap();
        let path = temp.path().join("big.bin");
        let contents: Vec<u8> = (0..2000usize).map(|i| (i % 251) as u8).collect();
        std::fs::write(&path, &contents).unwrap();
        let posix = host_posix(&path);
        let size = contents.len() as u64;
        let mtime = mtime_secs(&path);

        let mut source = open_source(&posix, size, mtime).unwrap();
        assert_eq!(
            source.read_bounded(1999, || Ok(())).unwrap_err(),
            Status::TooLarge
        );
        let mut calls = 0;
        let result = source.read_bounded(size, || {
            calls += 1;
            if calls >= 2 {
                Err(Status::Canceled)
            } else {
                Ok(())
            }
        });
        assert_eq!(result.unwrap_err(), Status::Canceled);
        let result = source.read_bounded(size, || Err(Status::Timeout));
        assert_eq!(result.unwrap_err(), Status::Timeout);

        let mut source = open_source(&posix, size, mtime).unwrap();
        let result = source.read_bounded(size, || Ok(()));
        assert_eq!(result.unwrap(), contents);

        // Appending after open changes identity and is detected.
        let mut source = open_source(&posix, size, mtime).unwrap();
        let mut file = std::fs::OpenOptions::new()
            .append(true)
            .open(&path)
            .unwrap();
        std::io::Write::write_all(&mut file, b"more").unwrap();
        drop(file);
        assert!(!source.is_unchanged());
        assert_eq!(
            source.read_bounded(100_000, || Ok(())).unwrap_err(),
            Status::SourceChanged
        );
    }

    #[cfg(unix)]
    #[test]
    fn unix_rejects_symlinks_devices_fifos_and_replacements() {
        use std::ffi::CString;
        use std::os::unix::fs::symlink;

        let temp = tempdir().unwrap();
        let target = temp.path().join("target.bin");
        let contents = b"target";
        std::fs::write(&target, contents).unwrap();
        let mtime = mtime_secs(&target);
        let link = temp.path().join("link.bin");
        symlink(&target, &link).unwrap();
        assert_eq!(
            open_source(link.to_str().unwrap(), contents.len() as u64, mtime).err(),
            Some(Status::NotRegular)
        );
        if std::path::Path::new("/dev/null").exists() {
            assert_eq!(
                open_source("/dev/null", 0, 0).err(),
                Some(Status::NotRegular)
            );
        }
        assert_eq!(open_source("/", 0, 0).err(), Some(Status::NotRegular));

        let fifo = temp.path().join("fifo");
        let c_fifo = CString::new(fifo.to_str().unwrap()).unwrap();
        // SAFETY: mkfifo takes a valid NUL-terminated path and a creation mode.
        let rc = unsafe { libc::mkfifo(c_fifo.as_ptr(), 0o600) };
        assert_eq!(rc, 0);
        assert_eq!(
            open_source(fifo.to_str().unwrap(), 0, 0).err(),
            Some(Status::NotRegular)
        );

        // Replacing the pathname with a different inode is detected even when
        // the listing metadata is otherwise unchanged.
        let path = temp.path().join("replace.bin");
        std::fs::write(&path, contents).unwrap();
        let posix = path.to_str().unwrap().to_owned();
        let source = open_source(&posix, contents.len() as u64, mtime).unwrap();
        let replacement = temp.path().join("replacement.bin");
        std::fs::write(&replacement, b"other!").unwrap();
        std::fs::rename(&replacement, &path).unwrap();
        assert!(!source.is_unchanged());
        drop(source);

        // Replacing the path with a symlink after a successful open is also
        // detected and never followed by a later open.
        let path2 = temp.path().join("replace-link.bin");
        std::fs::write(&path2, contents).unwrap();
        let posix2 = path2.to_str().unwrap().to_owned();
        let source = open_source(&posix2, contents.len() as u64, mtime).unwrap();
        std::fs::remove_file(&path2).unwrap();
        let other = temp.path().join("other.bin");
        std::fs::write(&other, contents).unwrap();
        symlink(&other, &path2).unwrap();
        assert!(!source.is_unchanged());
        drop(source);
        assert_eq!(
            open_source(&posix2, contents.len() as u64, mtime).err(),
            Some(Status::NotRegular)
        );
    }

    #[test]
    fn non_root_check_is_boolean_and_uid_exposed() {
        let _ = is_root_user();
        #[cfg(unix)]
        {
            // SAFETY: geteuid has no preconditions.
            assert_eq!(current_effective_uid(), unsafe { libc::geteuid() as u32 });
        }
    }
}

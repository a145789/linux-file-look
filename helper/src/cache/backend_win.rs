//! Portable `std::fs` cache backend used by non-Unix development hosts
//! (Windows unit tests). Production Linux builds use `backend_unix`.

use super::*;
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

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
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => return EntryStat::Missing,
            Err(err) if err.kind() == std::io::ErrorKind::PermissionDenied => {
                return EntryStat::Unsafe
            }
            Err(_) => return EntryStat::Io,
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
            } else if err.kind() == std::io::ErrorKind::PermissionDenied {
                EntryReadError::Unsafe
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
                } else if err.kind() == std::io::ErrorKind::PermissionDenied {
                    EntryReadError::Unsafe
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
            file,
        })
    }

    pub fn write_atomic(
        &self,
        name: &str,
        bytes: &[u8],
        mtime: SystemTime,
    ) -> std::io::Result<()> {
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
                file.set_modified(mtime)?;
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

    pub fn set_mtime(
        &self,
        name: &str,
        entry: &EntryRead,
        time: SystemTime,
    ) -> std::io::Result<()> {
        // A read-only Windows handle lacks FILE_WRITE_ATTRIBUTES, so fall back
        // to a writable handle for the test backend when necessary.
        if entry.file.set_modified(time).is_ok() {
            return Ok(());
        }
        let path = self.entries.join(name);
        let file = std::fs::OpenOptions::new().write(true).open(&path)?;
        file.set_modified(time)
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
            let path = self.entries.join(&name);
            let size = std::fs::symlink_metadata(&path)
                .ok()
                .filter(|m| m.is_file())
                .map(|m| m.len())
                .unwrap_or(0);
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

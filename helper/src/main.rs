use std::ffi::OsStr;
use std::io::Write;
use std::path::{Path, PathBuf};

use lfl_thumb_helper::engine::{self, EngineConfig};
use lfl_thumb_helper::source::is_root_user;
use sha2::{Digest, Sha256};

#[derive(Clone)]
struct RunningExe {
    path: PathBuf,
    #[cfg(unix)]
    identity: Option<(u64, u64)>,
}

impl RunningExe {
    fn capture() -> Result<Self, String> {
        let path = std::env::current_exe()
            .map_err(|e| format!("cannot resolve helper executable: {e}"))?;
        #[cfg(unix)]
        let identity = {
            use std::os::unix::fs::MetadataExt;
            std::fs::symlink_metadata(&path)
                .ok()
                .map(|meta| (meta.dev(), meta.ino()))
        };
        Ok(Self {
            path,
            #[cfg(unix)]
            identity,
        })
    }
}

fn sha256_file(path: &Path) -> std::io::Result<[u8; 32]> {
    use std::io::Read;
    let mut file = std::fs::File::open(path)?;
    let mut hasher = Sha256::new();
    let mut buf = [0u8; 16 * 1024];
    loop {
        match file.read(&mut buf) {
            Ok(0) => return Ok(hasher.finalize().into()),
            Ok(n) => hasher.update(&buf[..n]),
            Err(err) if err.kind() == std::io::ErrorKind::Interrupted => continue,
            Err(err) => return Err(err),
        }
    }
}

fn sha256_running_executable(exe_path: &Path) -> Result<[u8; 32], String> {
    #[cfg(target_os = "linux")]
    {
        if let Ok(digest) = sha256_file(Path::new("/proc/self/exe")) {
            return Ok(digest);
        }
    }
    sha256_file(exe_path).map_err(|e| format!("cannot read running executable: {e}"))
}

fn parse_args<I, S>(args: I) -> bool
where
    I: IntoIterator<Item = S>,
    S: AsRef<OsStr>,
{
    let mut iter = args.into_iter();
    matches!(
        (
            iter.next().as_ref().and_then(|v| v.as_ref().to_str()),
            iter.next()
        ),
        (Some("--stdio"), None)
    )
}

fn is_session_parent(parent: &Path) -> bool {
    let Some(name) = parent.file_name().and_then(|part| part.to_str()) else {
        return false;
    };
    let Some(hex) = name.strip_prefix("s-") else {
        return false;
    };
    !hex.is_empty() && hex.bytes().all(|b| b.is_ascii_hexdigit())
}

/// Best-effort cleanup of a helper installed in a session directory named
/// `s-<hex>/lfl-thumb-helper`. The file is only unlinked when it is still the
/// exact regular inode we started from, and the parent directory is only
/// removed if empty. Test/binaries with any other filename or parent are
/// never touched.
fn cleanup_session_install(running: &RunningExe) {
    if running.path.file_name() != Some(OsStr::new("lfl-thumb-helper")) {
        return;
    }
    let Some(parent) = running.path.parent() else {
        return;
    };
    if !is_session_parent(parent) {
        return;
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::MetadataExt;
        let Some((dev, ino)) = running.identity else {
            return;
        };
        let Ok(meta) = std::fs::symlink_metadata(&running.path) else {
            return;
        };
        if !meta.file_type().is_file() || meta.dev() != dev || meta.ino() != ino {
            return;
        }
        if std::fs::remove_file(&running.path).is_ok() {
            let _ = std::fs::remove_dir(parent);
        }
    }
    #[cfg(not(unix))]
    {
        let Ok(meta) = std::fs::symlink_metadata(&running.path) else {
            return;
        };
        if meta.file_type().is_symlink() || !meta.is_file() {
            return;
        }
        if std::fs::remove_file(&running.path).is_ok() {
            let _ = std::fs::remove_dir(parent);
        }
    }
}

fn lower_process_priority() {
    #[cfg(target_os = "linux")]
    {
        // Best-effort: lower CPU scheduling priority so normal-priority
        // services always preempt the helper under contention. Non-root users
        // are allowed to raise nice values; if the caller already launched us
        // at a lower priority (e.g. nice -n 19), this fails harmlessly and
        // preserves the stricter limit.
        unsafe {
            let _ = libc::setpriority(libc::PRIO_PROCESS, 0, 10);
        }
        // Best-effort: lower disk I/O priority (IOPRIO_WHO_PROCESS=1,
        // IOPRIO_CLASS_BE=2, level=6). Ignore failures (e.g. container seccomp
        // policies blocking ioprio_set).
        const IOPRIO_WHO_PROCESS: libc::c_int = 1;
        const IOPRIO_CLASS_BE: libc::c_int = 2;
        const IOPRIO_CLASS_SHIFT: libc::c_int = 13;
        let ioprio: libc::c_int = (IOPRIO_CLASS_BE << IOPRIO_CLASS_SHIFT) | 6;
        unsafe {
            let _ = libc::syscall(libc::SYS_ioprio_set, IOPRIO_WHO_PROCESS, 0 as libc::c_int, ioprio);
        }
    }
}

fn run_installed(running: &RunningExe) -> i32 {
    if is_root_user() {
        let _ = writeln!(
            std::io::stderr(),
            "lfl-thumb-helper: refusing to run as root"
        );
        return 1;
    }
    lower_process_priority();
    let binary_sha256 = match sha256_running_executable(&running.path) {
        Ok(digest) => digest,
        Err(message) => {
            let _ = writeln!(std::io::stderr(), "lfl-thumb-helper: {message}");
            return 1;
        }
    };

    let stdin = std::io::stdin();
    let stdout = std::io::stdout();
    engine::run(
        stdin,
        stdout.lock(),
        EngineConfig {
            binary_sha256,
            cache_base_override: None,
        },
    )
}

fn real_main() -> i32 {
    // Argument errors are the only exit path that must never touch the
    // installed session binary. Every other outcome (including protocol
    // errors and fatal I/O failures) attempts the exact-inode self-cleanup.
    if !parse_args(std::env::args_os().skip(1)) {
        let _ = writeln!(std::io::stderr(), "usage: lfl-thumb-helper --stdio");
        return 2;
    }
    let running = match RunningExe::capture() {
        Ok(running) => running,
        Err(message) => {
            let _ = writeln!(std::io::stderr(), "lfl-thumb-helper: {message}");
            return 1;
        }
    };
    let code = run_installed(&running);
    cleanup_session_install(&running);
    code
}

fn main() {
    std::process::exit(real_main());
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn arguments_are_exactly_stdio() {
        assert!(parse_args(["--stdio"]));
        assert!(!parse_args(std::iter::empty::<&str>()));
        assert!(!parse_args(["--stdio", "--stdio"]));
        assert!(!parse_args(["--help"]));
        assert!(!parse_args(["--stdio=1"]));
    }

    #[test]
    fn session_parent_matching_is_exact() {
        assert!(is_session_parent(Path::new("/tmp/lfl/s-a1B2")));
        assert!(!is_session_parent(Path::new("/tmp/lfl/s-")));
        assert!(!is_session_parent(Path::new("/tmp/lfl/s-xyz")));
        assert!(!is_session_parent(Path::new("/tmp/lfl/session-a1")));
        assert!(!is_session_parent(Path::new("/tmp/lfl/target")));
    }

    #[test]
    fn cleanup_unlinks_only_the_matching_session_install() {
        let temp = tempfile::tempdir().unwrap();
        let session = temp.path().join("s-a1B2c3");
        std::fs::create_dir(&session).unwrap();
        let installed = session.join("lfl-thumb-helper");
        std::fs::write(&installed, b"helper").unwrap();
        #[cfg(unix)]
        let identity = {
            use std::os::unix::fs::MetadataExt;
            let meta = std::fs::symlink_metadata(&installed).unwrap();
            Some((meta.dev(), meta.ino()))
        };
        #[cfg(not(unix))]
        let identity: Option<(u64, u64)> = {
            let _ = &installed;
            None
        };
        let _ = &identity;
        let running = RunningExe {
            path: installed.clone(),
            #[cfg(unix)]
            identity,
        };
        cleanup_session_install(&running);
        assert!(!installed.exists(), "session install should be unlinked");
        assert!(
            !session.exists(),
            "empty session directory should be removed"
        );

        // A different inode at the same path is never removed.
        let session = temp.path().join("s-deadbeef");
        std::fs::create_dir(&session).unwrap();
        let installed = session.join("lfl-thumb-helper");
        std::fs::write(&installed, b"replacement").unwrap();
        #[cfg(unix)]
        let identity = {
            use std::os::unix::fs::MetadataExt;
            let meta = std::fs::symlink_metadata(&installed).unwrap();
            Some((meta.dev(), meta.ino().wrapping_add(1)))
        };
        #[cfg(not(unix))]
        let identity: Option<(u64, u64)> = {
            let _ = &installed;
            None
        };
        let _ = &identity;
        let running = RunningExe {
            path: installed.clone(),
            #[cfg(unix)]
            identity,
        };
        cleanup_session_install(&running);
        #[cfg(unix)]
        assert!(installed.exists(), "mismatched inode must be preserved");
        let _ = identity;
    }
}

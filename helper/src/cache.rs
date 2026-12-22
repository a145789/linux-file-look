//! Owner-only persistent thumbnail cache with CRC/digest validation, atomic
//! writes and LRU/TTL maintenance.
//!
//! On Unix every managed directory is opened relative to its parent with
//! `O_DIRECTORY|O_NOFOLLOW`; entry checks and writes use `openat`/`fstatat`/
//! `renameat`/`unlinkat`. The `std::fs` backend is compiled only for Windows
//! unit tests, where Unix ownership/mode checks do not exist.
//!
//! The implementation is split into:
//! - `format`: key derivation, header/CRC/payload validation and shared types
//! - `backend_unix` / `backend_win`: directory-relative filesystem operations
//! - `store`: inventory, LRU/TTL eviction, startup/periodic reconcile and the
//!   public `Cache` handle

#[path = "cache/format.rs"]
mod format;
#[path = "cache/store.rs"]
mod store;
#[cfg(unix)]
#[path = "cache/backend_unix.rs"]
mod backend;
#[cfg(not(unix))]
#[path = "cache/backend_win.rs"]
mod backend;

use format::*;

pub use format::{
    cache_key, CacheConfig, CachedThumbnail, Clock, CACHE_ENTRY_VERSION, CACHE_HEADER_LEN,
    CACHE_HEADER_MAGIC, CACHE_KEY_DOMAIN, CACHE_SPEC_VERSION, MAX_CACHE_ENTRY_BYTES,
};
pub use store::Cache;

#[cfg(test)]
mod tests;
#[cfg(test)]
mod extra_tests;

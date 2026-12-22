# lfl-thumb-helper

`lfl-thumb-helper` is the optional, standalone Linux thumbnail helper for
Linux File Look. It is a static Rust executable with no external runtime
dependency and speaks only the versioned stdin/stdout protocol in
[`docs/THUMBNAIL_HELPER_PROTOCOL.md`](../docs/THUMBNAIL_HELPER_PROTOCOL.md).
It accepts only `--stdio`, refuses to start as root, never modifies source
files, never forks/execs, never opens sockets, and writes diagnostics only to
stderr.

## Build

```powershell
# Default output: internal/thumbhelper/assets/ (embedding step for Go)
pwsh -File helper/build.ps1

# Build into another directory without touching Go files:
pwsh -File helper/build.ps1 -OutDir helper/dist/assets
```

The script:

- selects an installed Rust toolchain whose `rustc --version` is exactly
  `1.98.1` (matching `rust-toolchain.toml` and `Cargo.toml`), using a
  process-local `RUSTUP_TOOLCHAIN` when the installed directory is named
  `stable-*` rather than `1.98.1-*`;
- uses the caller's existing `CARGO_HOME` / `RUSTUP_HOME` (or rustup's
  default home) without overriding them, and sets `CARGO_NET_OFFLINE=true`,
  `CARGO_INCREMENTAL=0`, `SOURCE_DATE_EPOCH=0`;
- builds `x86_64-unknown-linux-musl` and `aarch64-unknown-linux-musl` with
  `cargo build --locked --offline --release --target ...`;
- uses the toolchain's bundled `rust-lld.exe` (with the target's
  self-contained musl CRT/libc) when no host `cc` is available;
- passes linker/remap flags through `CARGO_ENCODED_RUSTFLAGS` (0x1f-separated,
  with `RUSTFLAGS` cleared) so paths with spaces work and an inherited
  `CARGO_ENCODED_RUSTFLAGS` cannot drop them; `CARGO_HOME` defaults to
  `~/.cargo` when unset; builds a static non-PIE executable
  (`relocation-model=static`) with release LTO, `codegen-units=1`,
  `opt-level="z"`, `strip`, `panic="abort"`;
- verifies each output is little-endian ELF64 with the expected machine
  (`62` x86-64, `183` AArch64), valid 64-bit program-header bounds (rejecting
  `phnum == 0`/`PN_XNUM`), at least one `PT_LOAD`, no `PT_INTERP` and no
  `PT_DYNAMIC`;
- writes `lfl-thumb-helper-linux-amd64`,
  `lfl-thumb-helper-linux-arm64`, and `manifest.json` with lowercase
  SHA-256 and exact byte sizes.

`Cargo.lock` pins every dependency. To keep builds completely offline and
independent of the machine's registry cache state, the 44 locked crates are
vendored in `vendor/` with verified `.cargo-checksum.json`;
`.cargo/config.toml` redirects `crates-io` to this vendored directory and
forces offline mode. No network access is used.

### Reproducibility

Clean builds in different target directories produced identical bytes for
both targets. `SOURCE_DATE_EPOCH=0`, deterministic profiles, no build script,
stripped symbols, and remapped source paths remove timestamps and checkout
paths from the artifacts. Repeated builds reuse Cargo's target cache and do
not relink.

## Test

```powershell
pwsh -File helper/test.ps1
# or, after setting RUSTUP_TOOLCHAIN to an installed rustc 1.98.1 toolchain:
cd helper; cargo test --offline --locked
```

On the Windows development host the suite runs the real helper executable
through stdin/stdout. It covers protocol framing/validation, credit-gated
multi-chunk output, cache hits/clear/stats, cancellation before output and
after a partial result, error statuses, processing timeout recovery, clean
EOF/Shutdown, malformed-frame exit, exact `--stdio` argument refusal,
all image formats, animated GIF/WebP first frames, EXIF orientations 1–8 in
both TIFF byte orders, alpha preservation, pixel/source/output limits,
canonical path rules, open/read identity checks, read-only sources, cache
keys/header/CRC, ownership/permissions, symlink attacks, atomic concurrent
writes, LRU/TTL and multi-instance writes.

Three tests are Unix-only (`cfg(unix)`): cache filesystem
owner/mode/symlink/openat behavior, source symlink/FIFO/replacement checks,
and the integration test for `s-<hex>` session self-unlink. Those tests and
the Unix cache backend are compiled by `cargo check --all-targets` for both
musl targets, but could not be executed on this Windows host (43 tests
executed, 46 exist for a Unix host). All other checks run on Windows through
the `std::fs` test fallback. No Linux host/VM was available for end-to-end
Linux runtime validation.

## Artifacts and release identity

`HELPER_VERSION="1.0.0"` and `BUILD_ID="lfl-thumb-1.0.0-r1"` live in
`src/lib.rs`; `build.ps1` reads these constants to generate `manifest.json`
and the binary reports them in `HelloAck` together with the SHA-256 of the
running executable (`/proc/self/exe`, falling back to `current_exe()`).
Final manifest shape:

```json
{
  "schema": 1,
  "version": "1.0.0",
  "build_id": "lfl-thumb-1.0.0-r1",
  "protocol": 1,
  "capabilities": ["jpeg", "png", "cache", "cancel"],
  "targets": {
    "amd64": { "file": "lfl-thumb-helper-linux-amd64", "sha256": "...", "size": 0 },
    "arm64": { "file": "lfl-thumb-helper-linux-arm64", "sha256": "...", "size": 0 }
  }
}
```

Final artifact sizes and hashes are printed by `build.ps1` and stored in the
generated `manifest.json`.

## Implementation map

- `src/protocol.rs`: 20-byte framing, 65536-byte frame hard limit, exact
  v1 payload layouts (Hello 47, HelloAck 50+strings, ThumbRequest 24+path,
  ThumbData 48+data, CacheStats 72, CacheCleared 16, Ping/Pong 8), reserved
  bytes, lengths, request-id/sequence rules and direction validation.
- `src/engine.rs`: single protocol writer, input reader thread, two worker
  threads, bounded queue (16) and active-request cap (128), credit queue
  (initial zero, full `ThumbData` payload incl. 48-byte header), sequence
  numbering, cancellation suppression and worker lifecycle. `Shutdown` or
  clean stdin EOF exits 0; malformed/fatal protocol errors exit non-zero.
- `src/source.rs`: canonical absolute POSIX UTF-8 path validation and
  read-only opening with `O_RDONLY|O_NOFOLLOW|O_CLOEXEC|O_NONBLOCK` (also
  lstat/fstat type checks). Compares dev/ino/size/mtime_ns/ctime_ns before
  and after opening/reading/processing, plus request size and floored mtime
  seconds. Bounded 64 KiB chunk reads never exceed `source_max_bytes`.
- `src/image.rs`: JPEG/PNG/GIF/WebP/BMP decode with header dimension checks
  before full decode, GIF/WebP first frame, JPEG APP1 TIFF orientation
  parser (little/big endian) applied before resizing, aspect-fit without
  cropping/upscaling (min 1 px), RGBA PNG for any alpha <255, JPEG otherwise,
  JPEG quality reduction to stay within 128 KiB, and cooperative
  cancellation/timeout checkpoints. Truncated JPEG streams lacking a real
  post-SOS EOI marker are rejected as corrupt even though the decoder is
  lenient.
- `src/cache.rs`: owner-only persistent cache and cache-safe std fallback for
  Windows tests.
- `src/main.rs`: root/argument refusal, executable SHA-256, the four
  capability bits (JPEG/PNG/cache/cancel), and exact
  `s-<hex>/lfl-thumb-helper` self-cleanup on normal
  exit only (same inode, empty parent removed only if empty).

## Persistent cache (private to this helper)

Location: `${XDG_CACHE_HOME:-$HOME/.cache}/linux-file-look/thumbs/v1/`.
Only absolute `XDG_CACHE_HOME` / `HOME` values are accepted; otherwise cache
is disabled without failing thumbnails. Managed directories
`linux-file-look/thumbs/v1/entries` are created/opened one component at a
time with `mkdirat`/`openat(O_DIRECTORY|O_NOFOLLOW)` and must be owned by
`geteuid()` with exact mode `0700`. Entries are opened relative to the
opened entries directory with `O_NOFOLLOW`, and must be regular files owned
by the user with exact mode `0600`. Any unsafe/replaced symlink disables the
cache; clear/unlink only operate inside the opened entries fd and never
follow links. Long sessions also verify that `v1/entries` still names the
same directory inode. Only cache-shaped names (lowercase 64-hex entries and
`.tmp-*`) are examined or removed; unrelated files are ignored.

Key = SHA-256 over little-endian length-prefixed domain
`linux-file-look/thumbs/v1`, `u16 spec_version=1`, `u16 max_side`,
`u8 jpeg_quality`, `u32 path_len` + path bytes, then `u64 dev`, `u64 ino`,
`u64 size`, `i64 mtime_ns`, `i64 ctime_ns`. Cache filenames are lowercase
hex of this key.

Fixed 160-byte little-endian header:

| Offset | Size | Field |
|---:|---:|---|
| 0 | 8 | magic `LFLTHUMB` |
| 8 | 2 | entry version `1` |
| 10 | 2 | header length `160` |
| 12 | 2 | thumbnail spec version `1` |
| 14 | 1 | format (`1` JPEG, `2` PNG) |
| 15 | 1 | reserved zero |
| 16 | 2 | width (1..128) |
| 18 | 2 | height (1..128) |
| 20 | 4 | total payload length (1..131072) |
| 24 | 8 | created Unix seconds (TTL clock) |
| 32 | 8 | source dev |
| 40 | 8 | source inode |
| 48 | 8 | source size |
| 56 | 8 | source mtime_ns |
| 64 | 8 | source ctime_ns |
| 72 | 32 | cache key SHA-256 |
| 104 | 32 | payload SHA-256 |
| 136 | 20 | reserved zero |
| 156 | 4 | CRC32 (IEEE) over header bytes 0..156 followed by payload |
| 160 | total_len | encoded JPEG/PNG bytes |

Lookup validates file type/owner/mode/size, header fields, key digest,
source identity, CRC32, payload SHA-256 and length. Bad entries are misses,
counted as errors, and unlinked. A hit updates file mtime to now for LRU.
TTL uses `created` and expires at age `>= ttl_secs`.

Stores write a random `.tmp-*` file in `entries` with `O_CREAT|O_EXCL|
O_NOFOLLOW`, mode 0600, set the LRU mtime on that descriptor, `fsync` the
file, `renameat` atomically over the entry, then best-effort `fsync` the
directory. Crashed stale temps older than one hour are swept. Startup
reconciliation scans the complete entries directory (no 8192-entry
truncation) with 64 full CRC/digest checks; per-write stores do not rescan
the directory and only enforce the LRU budget; long-session ticks inspect at
most 2048 rotated names with 8 full checks and retain prior inventory
metadata for unprocessed names. Lookup refreshes mtime through `futimens`
on the already-open validated descriptor. Transient open/stat errors
(`EMFILE`, `ENFILE`, `ENOMEM`, `EIO`, ...) are misses that never unlink an
entry; `EINTR` is retried. `cache_ttl_secs == 0` disables the persistent
cache entirely without touching existing files. Clearing removes only
cache-shaped entry/temp files in `entries`, counts only successful removals,
keeps inventory for failed removals, and leaves unrelated files, `v1`,
install paths and user files untouched.

Cache failures never fail thumbnail generation: lookup misses fall through
to decoding, and write/reconcile errors only increment counters.

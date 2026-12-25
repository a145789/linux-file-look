# Helper stdio protocol (v1 + negotiated capabilities)

This document is the wire contract shared by the Rust helper
(`helper/`) and the Go client (`internal/thumbhelper/`). The helper is
started with the single fixed argument `--stdio`; it speaks only on stdin and
stdout. Diagnostic text, if any, goes to stderr.

## Framing

Every frame has a 20-byte little-endian header followed by `payload_len` bytes:

| Offset | Size | Field |
|---:|---:|---|
| 0 | 4 | magic `LFLH` |
| 4 | 1 | protocol version (`1`) |
| 5 | 1 | frame type |
| 6 | 2 | flags (must be zero in v1) |
| 8 | 4 | request id (`0` for connection-level frames) |
| 12 | 4 | sequence (chunk index for `ThumbData`; otherwise `0`) |
| 16 | 4 | payload length |

The hard limit for a complete frame is **65536 bytes**, so `payload_len` is at
most `65516`. A malformed header, unknown type, non-zero reserved flag,
oversized length, trailing garbage or a payload that fails its type's length
check is a fatal protocol error: the helper exits non-zero and the client
closes the companion connection and falls back to file icons.

All multi-byte integers are little-endian. Strings are UTF-8 byte sequences
with an explicit length; paths are raw POSIX path bytes and must be valid
UTF-8 in v1. Request ids are non-zero and unique among active requests.

## Frame types

| Type | Name | Direction | Payload |
|---:|---|---|---|
| 1 | `Hello` | client → helper | 47 bytes |
| 2 | `HelloAck` | helper → client | 50 + version_len + build_len |
| 3 | `Credit` | client → helper | 4 bytes |
| 4 | `ThumbRequest` | client → helper | 24 + path_len |
| 5 | `ThumbData` | helper → client | 48 + data_len |
| 6 | `Cancel` | client → helper | 0 bytes |
| 7 | `CacheQuery` | client → helper | 0 bytes |
| 8 | `CacheStats` | helper → client | 72 bytes |
| 9 | `CacheClear` | client → helper | 0 bytes |
| 10 | `CacheCleared` | helper → client | 16 bytes |
| 11 | `Ping` | client → helper | 8 bytes |
| 12 | `Pong` | helper → client | 8 bytes |
| 13 | `Shutdown` | client → helper | 0 bytes |
| 14 | `Error` | helper → client | 2 + message_len |
| 15 | `ImagePreviewRequest` | client → helper | 24 + path_len |
| 16 | `ImagePreviewData` | helper → client | 56 + data_len |
| 17 | `ProbeReadRequest` | client → helper | 24 + path_len |
| 18 | `ProbeReadData` | helper → client | 28 + data_len |
| 19 | `StreamReadRequest` | client → helper | 40 + path_len |
| 20 | `StreamCredit` | client → helper | 4 bytes |
| 21 | `StreamData` | helper → client | 56 + data_len |
| 22 | `ListDirRequest` | client → helper | 8 + path_len |
| 23 | `ListDirData` | helper → client | 12 + data_len |
| 24 | `VideoProbeRequest` | client → helper | 24 + path_len |
| 25 | `VideoProbeData` | helper → client | 24 + codec strings |

### `Hello` (client → helper)

| Field | Type | Meaning |
|---|---|---|
| `protocol` | u16 | must be `1` |
| `max_credit` | u32 | must be `2097152` (2 MiB) |
| `cache_max_bytes` | u64 | persistent cache budget |
| `cache_ttl_secs` | u64 | persistent cache TTL in seconds; `0` disables the persistent cache completely (no reads, writes, or maintenance; `HelloAck` reports `cache_enabled=0`, `cache_safe=0` and existing cache files are left untouched) |
| `source_max_bytes` | u64 | automatic thumbnail source byte limit |
| `source_max_pixels` | u64 | automatic thumbnail source pixel limit |
| `request_timeout_ms` | u32 | per-image processing budget |
| `max_side` | u16 | maximum output bounding box the client will request, 96–384 |
| `jpeg_quality` | u8 | 1–100 |
| `flags` | u8 | must be `0` |
| `reserved` | u8 | must be `0` |

### `HelloAck` (helper → client)

| Field | Type | Meaning |
|---|---|---|
| `protocol` | u16 | `1` |
| `version_len` | u16 | length of helper version string |
| `build_len` | u16 | length of build id string |
| `capabilities` | u32 | bit 0 = JPEG, bit 1 = PNG, bit 2 = cache, bit 3 = cancel, bit 4 = image preview, bit 5 = probe read, bit 6 = stream read, bit 7 = list dir, bit 8 = video probe |
| `uid` | u32 | effective uid; must not be `0` |
| `cache_enabled` | u8 | 1 if the private cache is usable |
| `cache_safe` | u8 | 1 if cache passed ownership/permission checks |
| `reserved` | u16 | zero |
| `binary_sha256` | 32 bytes | SHA-256 of the running helper executable |
| `version` | `version_len` bytes | helper version |
| `build_id` | `build_len` bytes | build identifier |

Fixed prefix size is 50 bytes: `2+2+2+4+4+1+1+2+32`.

The client checks the protocol, version, build id, executable digest,
capabilities and non-root uid against the embedded manifest before sending
any thumbnail request.

Optional extensions are negotiated through additional `capabilities` bits.
Old helpers that omit a bit keep working on the original thumbnail protocol;
the client uses the extension only when both the bit and the typed session
method are present. Unsupported or failed optional requests fall back to the
existing read-only SFTP path without closing the main browsing connection.

### `Credit` (client → helper)

Payload is one u32 `bytes` (1..2097152). The helper tracks
`outstanding_credit`: it starts at zero and increases by each `Credit`, and
decreases by the full payload length of every `ThumbData` frame written. The
helper never sends a `ThumbData` frame whose payload length exceeds available
credit. For a successful result it clips each chunk to the remaining credit
(`min(remaining_data, 65468, outstanding_credit - 48)`), so even a small credit
window such as 4 KiB streams contiguous non-empty chunks instead of waiting for
a maximal frame; a frame is only emitted once its 48-byte header plus at least
one data byte fit. Error frames need 48 bytes of credit. A credit grant that
would make total unconsumed credit exceed 2 MiB is a fatal protocol error. The
client grants an initial window after `HelloAck` and replenishes consumed
payload bytes as frames arrive.

### `ThumbRequest` (client → helper)

| Field | Type | Meaning |
|---|---|---|
| `max_side` | u16 | requested bounding box (96–384 and no larger than `Hello.max_side`; otherwise `invalid_request`) |
| `flags` | u16 | zero |
| `source_size` | u64 | size observed in the directory listing |
| `source_mtime_secs` | i64 | listing mtime in Unix seconds (floor) |
| `path_len` | u32 | path length in bytes |
| `path` | `path_len` bytes | canonical absolute POSIX path |

The fixed prefix is 24 bytes: `max_side(2) flags(2) size(8) mtime(8) len(4)`.

The path must start with `/`, contain no NUL, no empty component, no `.` or
`..` component, no trailing slash (except `/`) and must satisfy
`path.Clean(path) == path`. Invalid requests receive `invalid_request` and
never touch the filesystem.

The helper opens the source read-only with
`O_NOFOLLOW|O_CLOEXEC|O_NONBLOCK|O_NOCTTY`, accepts only regular files
(re-checking `S_IFREG` on the opened descriptor), verifies the opened file's
size and mtime seconds against
the request, reads at most `source_max_bytes` (bounded read; never trusts the
directory size alone), and verifies `dev/ino/size/mtime_ns/ctime_ns` before
and after reading, plus the path's `lstat` identity before and after. Any
mismatch yields `source_changed`; no thumbnail for the old identity is
returned. Symlinks, devices, FIFOs, sockets and directories are rejected.

### `ThumbData` (helper → client)

| Field | Type | Meaning |
|---|---|---|
| `status` | u8 | see table below |
| `format` | u8 | 0 = none, 1 = JPEG, 2 = PNG |
| `width` | u16 | output pixel width |
| `height` | u16 | output pixel height |
| `flags` | u16 | bit 0 = persistent cache hit |
| `total_len` | u32 | total encoded thumbnail bytes |
| `offset` | u32 | byte offset of `data` in the encoded thumbnail |
| `sha256` | 32 bytes | SHA-256 of the complete encoded thumbnail (zero for errors) |
| `data` | remaining bytes | chunk of encoded thumbnail |

`status` values: `0 ok`, `1 invalid_request`, `2 not_found`, `3 not_regular`,
`4 too_large`, `5 too_many_pixels`, `6 unsupported`, `7 corrupt`, `8 timeout`,
`9 source_changed`, `10 io_error`, `11 canceled`, `12 busy`.

For an error, the helper sends one frame with `format=0`, zero dimensions,
zero lengths/offset and no data. For success it sends frames with sequence
numbers `0,1,2,…`; each carries the same `status`, format, dimensions, total
length and digest, and consecutive non-overlapping data. The cache-hit flag is
read from the first chunk. `total_len` is at
most 524288 bytes (512 KiB). Frames with `offset == 0` start a new result; the client
rejects non-contiguous or oversized results as a fatal protocol error. The
helper may interleave chunks of up to two active requests.

### `Cancel` (client → helper)

`request_id` in the header identifies the request to cancel. The helper marks
queued work canceled and suppresses any remaining frames for it. A running
image decode polls cancellation/timeout while reading compressed input (via a
checked reader), between decode/resize/encode stages, and discards its result
if canceled. Unknown or already-finished ids are ignored.

### Cache commands

`CacheQuery` and `CacheClear` use a fresh non-zero request id and empty
payload. `CacheStats` echoes the id and carries:

| Field | Type |
|---|---|
| `used_bytes` | u64 |
| `max_bytes` | u64 |
| `entries` | u64 |
| `hits` | u64 |
| `misses` | u64 |
| `evictions` | u64 |
| `writes` | u64 |
| `errors` | u64 |
| `enabled` | u8 |
| `safe` | u8 |
| `reserved` | u16 |
| `reserved2` | u32 |

Total payload length is 72 bytes: `8*8 + 1 + 1 + 2 + 4`.

`CacheCleared` echoes the id and carries `removed_bytes: u64`,
`removed_entries: u64`; remaining bytes are zero. Clearing removes only files
inside this helper's own cache entries directory, never follows symlinks and
never touches the runtime install or user files.

### Ping, Shutdown, Error

`Ping` carries an 8-byte opaque nonce with `request_id=0, seq=0`; `Pong`
echoes it with `request_id=0, seq=0`.
`Shutdown` uses `request_id=0, seq=0` and asks the helper to exit cleanly
after finishing the current frame.
`Hello`, `Credit`, `Ping`, `Shutdown` and connection-level `Error` frames use
`request_id=0, seq=0`. `ThumbRequest` uses a fresh non-zero request id and
`seq=0`; its `ThumbData` frames echo the id and number chunks from `seq=0`.
`Cancel` uses the target request's id and `seq=0`. `CacheQuery`/`CacheClear`
use a fresh non-zero id and `seq=0`, echoed by `CacheStats`/`CacheCleared`.
On EOF of stdin the helper also exits cleanly. `Error` carries `code: u16` and
UTF-8 message bytes; it is immediately followed by helper exit. On shutdown
the helper cancels active workers and waits at most about 250 ms for them to
finish before exiting; checked decode reads normally abort much sooner. Any
non-argument exit (including protocol errors and non-zero codes) attempts the
exact-inode self-cleanup of an installed `s-<hex>/lfl-thumb-helper`; argument
errors exit `2` without touching the installed file.

## Image output and cache contract

- First release has only the `list` profile: bounding box `max_side` (default
  256, presets: low=128, medium=256, high=384), aspect ratio preserved without cropping or stretching, at least one
  pixel on each side. JPEG and PNG decoding, GIF first frame, WebP and BMP are
  supported. EXIF orientation is read only from JPEG APP1 segments; other
  formats (including WebP EXIF/XMP chunks) have no orientation contract in v1
  and their metadata chunks are never read. Orientation is applied after
  resizing the owned pixel buffer to the small thumbnail box, not to the full
  source image.
- Transparent sources are encoded as RGBA PNG so alpha is preserved; opaque
  sources are encoded as JPEG. Encoded output must not exceed 524288 bytes (512 KiB).
- Source size and declared pixel count are checked before full decode against
  the limits in `Hello` (defaults: 32 MiB, 32,000,000 pixels, 2 s processing
  budget). Decoders receive strict `Limits` derived from `source_max_pixels`
  (maximum width/height and allocation budget). PNG decoding ignores
  `iCCP`/`tEXt`/`zTXt`/`iTXt` metadata chunks without inflating them and
  strips 16-bit samples to 8-bit before allocation. GIF checks both the
  logical screen and the first image descriptor dimensions against the pixel
  budget before decoding. After decoding, a single owned RGBA/RGB buffer is
  consumed in place; opaque RGBA sources are compacted to RGB without a second
  full-size copy.
- The persistent cache key is SHA-256 over a domain tag, spec/algorithm
  version, max side, JPEG quality, canonical path bytes, and source identity
  `(dev, ino, size, mtime_ns, ctime_ns)`. Cache entries live under
  `${XDG_CACHE_HOME:-$HOME/.cache}/linux-file-look/thumbs/v1/entries/`, are
  owner-only (directories may carry an inherited setgid bit but must have no
  group/other permission bits; files are `0600`), and are written through a
  same-directory temporary file plus atomic rename. Each file begins with a
  fixed little-endian header containing magic/version/spec/format/dimensions/
  total length/created time/source identity/key digest/payload digest and a
  header CRC32 covering the header and payload. Access time for LRU is the
  file mtime, updated on a hit through the already-open validated descriptor
  (`futimens`) without reopening the pathname. Bad checksum, wrong version or
  unsafe entries (symlink, wrong owner/mode/type) are treated as cache misses
  and removed; transient I/O errors (`EMFILE`, `ENFILE`, `ENOMEM`, `EIO`,
  etc.) are misses that never delete a valid entry, and `EINTR` is retried.
  Startup reconciliation scans the complete entries directory without an
  8192-entry truncation; per-write stores do not rescan the directory, while
  cross-process reconciliation and stale-temp cleanup run from the
   low-frequency maintenance tick. `CacheClear` counts only entries actually
   removed and keeps inventory/used-bytes for removals that fail.

## Extension: `ImagePreview` (capability bit 4)

`ImagePreviewRequest` reuses the 24-byte `ThumbRequest` prefix
(`max_side(2) flags(2) size(8) mtime_secs(8) path_len(4)`) followed by the
canonical absolute POSIX path. `flags` must be zero and `max_side` must be in
`1..=4096`; an invalid request receives one `ImagePreviewData` error frame and
does not touch the filesystem. Source limits are independent of thumbnail
settings: at most 64 MiB, 16384 pixels per side and 100,000,000 pixels, with a
12-second processing budget. Cancellation and `source_changed` checks match
the thumbnail path, including re-verifying the opened identity and path after
reading and after encoding.

Decoding reuses the bounded image pipeline (PNG metadata skipping, GIF first
frame bounds, JPEG APP1 EXIF orientation 1..8). The orientation-corrected image
is resized to the requested bounding box before orientation is applied to the
small buffer. Transparent sources produce RGBA PNG; opaque sources produce
JPEG. Output is capped at 64 MiB. This path never reads or writes the
persistent thumbnail cache.

The response header is 56 bytes:

| Offset | Size | Field |
|---:|---:|---|
| 0 | 1 | `status` (same status table as `ThumbData`) |
| 1 | 1 | `format` (0 none, 1 JPEG, 2 PNG) |
| 2 | 2 | output `width` |
| 4 | 2 | output `height` |
| 6 | 2 | `flags` (zero) |
| 8 | 4 | original orientation-corrected `orig_width` |
| 12 | 4 | original orientation-corrected `orig_height` |
| 16 | 4 | `total_len` |
| 20 | 4 | `offset` |
| 24 | 32 | SHA-256 of the complete encoded output |
| 56 | … | chunk bytes |

Error frames have zero format, dimensions, lengths, offset, digest and no
data. Success chunks use consecutive `seq` values from zero and the same
48-byte-accounting credit rules as `ThumbData`, except each frame consumes its
full 56-byte header plus data payload. Preview chunks use lower output
priority than thumbnails so a large preview cannot starve list thumbnails.
The client replenishes consumed payload bytes, validates ordering and metadata,
checks the SHA-256 digest, rejects outputs outside the limits and decodes the
small result off the UI thread. The viewer keeps `orig_width/orig_height` for
its title. Corrupt/unsupported/over-limit results are shown directly without
re-fetching the original; timeout/busy/I/O failures and fatal companion errors
fall back to the existing pure-SFTP preview path.

## Extension: `ProbeRead` (capability bit 5)

`ProbeReadRequest` is a 24-byte prefix followed by the canonical path:
`flags(2) reserved(2) size(8) mtime_secs(8) path_len(4)`. Bit 0 of `flags`
asks for optional LZ4 body compression; all other bits and the reserved field
must be zero. The helper opens the regular file read-only with the same
non-following flags and identity verification as thumbnails, reads at most the
first 8 KiB and applies the exact `LooksBinary` rule (any NUL, or more than
10% invalid UTF-8 bytes counted byte-wise). A binary file returns
`is_binary=1`, its real `file_size`, the number of sniffed bytes, and an empty
body — no remaining file bytes are read or transferred. Empty files return a
successful empty non-binary result.

For text the helper continues reading up to 256 KiB in the same opened file.
`bytes_read` is the raw byte count before UTF-8 repair. `truncated` is set only
when `file_size > 256 KiB` and all 256 KiB were actually read. If requested,
the text is compressed as one LZ4 block and sent only when compression saves
at least 16 bytes; otherwise `codec=0` passes the bytes unchanged. The client
decompresses strictly to `raw_len` with a hard 256 KiB ceiling and then applies
the same UTF-8 replacement used by `preview.ReadText`. Thus a forged length or
malformed block fails the protocol instead of allocating without bound.

`ProbeReadData` has a 28-byte header:

| Offset | Size | Field |
|---:|---:|---|
| 0 | 1 | status (same table as `ThumbData`) |
| 1 | 1 | flags: bit 0 binary, bit 1 truncated, bit 2 compressed |
| 2 | 1 | codec: 0 raw, 1 LZ4 block |
| 3 | 1 | reserved zero |
| 4 | 8 | true `file_size` |
| 12 | 4 | `bytes_read` |
| 16 | 4 | `raw_len` (uncompressed text bytes) |
| 20 | 4 | total wire body length |
| 24 | 4 | chunk `offset` |
| 28 | … | chunk bytes |

Binary results and empty text use a header-only frame (`total_len=0`) and
consume 28 bytes of credit. Non-empty results stream consecutive `seq` chunks
under the same credit rules as thumbnails, with `offset` advancing by each
chunk. The request uses the normal thumbnail processing timeout. Client
`previewProbe` coalescing and `.ts` binary-to-video promotion remain unchanged;
successful helper results are materialized without a second SFTP open, and any
non-fatal helper failure (or a fatal companion failure after disabling only
the helper) falls back to the existing SFTP preflight.

## Extension: `StreamRead` (capability bit 6)

`StreamReadRequest` is a 40-byte prefix followed by the canonical path:
`offset(8) length(8) source_size(8) source_mtime_secs(8) flags(2) reserved(2)
path_len(4)`. Flags are bit 0 `adaptive compression` and bit 1 `read to EOF`
(`length` is then ignored and the opened file size defines the end). The
helper opens the regular source with the same non-following flags and listing
identity checks as thumbnails, seeks to `offset`, and reads sequentially in
at most 60 KiB raw chunks. At most `min(file_size, offset + length)` bytes are
read; a range beyond EOF succeeds with the available bytes. Identity is
re-verified after every successful stream and any change returns
`source_changed` as a terminal error frame.

Flow control is per stream: `StreamCredit` carries a non-zero u32 payload
(maximum 8 MiB total unconsumed credit per stream) and identifies the stream
by `request_id`. The Go client opens at most two concurrent streams, grants a
4 MiB window to each, and replenishes a data frame's full payload length only
after the consumer has read all raw bytes from that frame. The helper reserves
credit before reading each chunk and also limits queued stream frames to
128 KiB per stream, so a slow link leaves interactive frames (`Ping`,
thumbnails, probes, listings, media headers) at the front of the single
output loop instead of building a multi-megabyte stream backlog.

`StreamData` starts with a 56-byte header:

| Offset | Size | Field |
|---:|---:|---|
| 0 | 1 | status (same status table as `ThumbData`) |
| 1 | 1 | codec: 0 raw, 1 LZ4 block |
| 2 | 2 | flags: bit 0 EOF, bit 1 digest present |
| 4 | 8 | absolute raw file `raw_offset` of this chunk (next offset on EOF) |
| 12 | 4 | uncompressed chunk `raw_len` |
| 16 | 4 | wire `data_len` |
| 20 | 4 | reserved zero |
| 24 | 32 | stream digest on EOF, zero otherwise |
| 56 | … | encoded chunk bytes |

Data frames carry `flags=0`, a zero digest, `data_len == len(data)` and
`raw_len > 0`; raw frames have equal lengths, LZ4 frames must be strictly
smaller than raw. For `adaptive compression`, the helper tests each chunk until
the first one fails to shrink by more than 10%; that chunk and every following
chunk pass through raw with no compression work. Video ranges do not request
adaptive compression. The terminal EOF frame has `flags=3`, `codec=0`,
`raw_len=data_len=0`, no data and the SHA-256 of all raw bytes streamed from
`offset` to EOF. It consumes 56 bytes of credit. Error frames have status other
than OK and zero fields/data; after any data they use the next `seq`.

The client decompresses LZ4 chunks only against the
declared `raw_len` with a hard 256 KiB chunk ceiling, checks monotonic offsets,
hashes every recovered raw byte, and exposes only a bare `io.EOF` after the
EOF digest matches. `Sum()` returns that digest for the caller's own `.part`
hash check. Digest mismatch is fatal to the companion session. Downloads and
drag-out staging use adaptive compression and verify bytes/hash/size before
atomic local rename; on helper failure they remove `.part` and leave any
existing destination untouched. Video range serving uses raw streams through a
dedicated reader and falls back to an independent main-SFTP read on failure;
a fatal helper error is dispatched to the UI thread to retire only the helper.

## Extension: `ListDir` (capability bit 7)

`ListDirRequest` is `flags(2) reserved(2) path_len(4)` followed by a canonical
absolute directory path; flags and reserved are zero. The helper opens the
directory with `O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC`, keeps that
descriptor for the whole listing, and reads entries in batches of at most 128.
On Linux each entry is inspected with `fstatat(dirfd, name, AT_SYMLINK_NOFOLLOW)`
so a symlink is reported as a symlink and never followed. Names that are
empty, `.`, `..`, contain slash/NUL, or are not UTF-8 are skipped, matching the
normal listing filter. Cancellation is checked before every `readdir` and
between entries; closing the directory guard closes the descriptor immediately
with no detached readdir backlog.

`ListDirData` starts with `status(1) flags(1) reserved(2) entry_count(4)
data_len(4)`. Success batches use `flags=0` and encode exactly `entry_count`
records, each:

| Size | Field |
|---:|---|
| 2 | name length |
| 1 | kind: 0 file, 1 dir, 2 symlink, 3 other |
| 1 | reserved zero |
| 8 | lstat size |
| 8 | mtime seconds (signed) |
| 4 | mtime nanoseconds |
| 4 | permission bits (`st_mode & 07777`) |
| name_len | UTF-8 name bytes |

The empty header-only frame with `flags=1` (`FINAL`) terminates a successful
listing. Error frames use `status != 0`, `flags=0`, zero count/length and no
data. Batches share the original thumbnail credit window and replenish credit
as each frame is consumed. The client sorts the combined entries, rebuilds
`remote.Entry` values (including mode/dir/symlink flags), and keeps existing
`FilterHidden`, selection ownership and navigation cancellation unchanged.
Per-request errors or a fatal companion error fall back to `sftpfs.List`; in
the fatal case only the helper session is retired via the UI thread.

## Extension: `VideoProbe` (capability bit 8)

`VideoProbeRequest` is `flags(2) reserved(2) size(8) mtime_secs(8) path_len(4)`
plus the canonical path; flags/reserved are zero. The helper opens the regular
file with the same non-following identity checks, then parses only the
container header:

- MP4/M4V/MOV: walks at most 512 top-level boxes by seeking to their headers
  (8/16-byte size/type, including extended size and size 0), reads `ftyp` brand
  plus at most one `moov` payload of **≤2 MiB**, and never reads `mdat` bytes.
  Inside `moov` it follows `trak -> mdia -> hdlr/minf -> stbl -> stsd` to
  label the first video/audio sample-entry fourcc (H.264, HEVC, VP9, AV1,
  MPEG-4, AAC, Opus, AC-3, etc.). It records `moov_offset/length` and whether
  `moov` follows `mdat`.
- MKV/WebM: reads at most the first **256 KiB** of EBML, checks the magic and
  `DocType` (`webm` vs Matroska), walks bounded nested elements, and maps the
  first video/audio TrackEntry `CodecID` values (VP8/VP9/AV1/H.264/HEVC,
  Opus/Vorbis/AAC/FLAC/AC-3). Malformed or oversized structures stop without
  panics or unbounded allocation.

The result is one `VideoProbeData` frame:
`status(1) container(1) flags(1) video_len(1) audio_len(1) reserved(1)
reserved(2) moov_offset(8) moov_length(4) reserved(4)` followed by UTF-8 video
and audio labels (each ≤64 bytes). Containers are 1 MP4, 2 MOV, 3 Matroska and
4 WebM. Flags bit 0 marks a compatibility risk (for the built-in player only
H.264 video with AAC/MP3 audio is treated as low risk; HEVC/VP9/AV1/VP8 or
other/unknown labels set the risk bit) and bit 1 marks a separated trailing
`moov`. A `moov` longer than 2 MiB yields `moov_length=0` (no warm-up range).
Errors carry zero metadata and no strings. Identity is rechecked after probing;
changes return `source_changed`.

The app runs the probe asynchronously for a ready video viewer. A risk result
publishes an early UI hint (`该视频编码可能无法在内置播放器播放，建议下载观看`)
through a separate viewer signal so the existing player is not recreated. When
`moov_offset/length` is present and `StreamRead` is negotiated, the app
prefetches that exact raw byte range through the helper stream (digest
verified) into a tiny bounded in-memory warm-up store (4 entries / 8 MiB,
keyed by path + size + mtime). `helperRangeReader` serves covered `ReadAt`
ranges directly from that store, avoiding repeated weak-network Range seeks
for tail-`moov` MP4s. Probe/prefetch failure is ignored for playback or falls
back to the main SFTP reader; a fatal helper error retires only the companion
session.

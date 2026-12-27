//! Single-writer stdio event loop, credit-controlled output queue and the
//! two-worker bounded thumbnail pool.

use std::collections::{HashMap, VecDeque};
use std::io::{BufWriter, Read, Write};
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{mpsc, Arc, Condvar, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use crate::cache::{cache_key, Cache, CacheConfig, CACHE_SPEC_VERSION};
use crate::codec::{lz4_compress, Lz4Compressor};
use crate::image::{process_image_owned, process_preview_image_owned, PreviewImage, Thumbnail};
use crate::probe::looks_binary;
use crate::protocol::{
    decode_client_frame, encode_error_payload, write_frame, write_frame_parts, ClientMessage, Frame,
    FrameType, Hello,
    HelloAck, ImagePreviewDataInfo, ImagePreviewRequest, ListDirDataInfo, ListDirRequest,
    ProbeDataInfo, ProbeReadRequest, Status, StreamDataInfo, StreamReadRequest, ThumbDataInfo,
    VideoProbeDataInfo, VideoProbeRequest, ALL_CAPABILITIES, IMAGE_PREVIEW_DATA_HEADER_LEN,
    IMAGE_PREVIEW_TIMEOUT_MS, LIST_DIR_DATA_HEADER_LEN, LIST_DIR_FLAG_FINAL, MAX_CREDIT,
    MAX_IMAGE_PREVIEW_SIDE, MAX_IMAGE_SOURCE_BYTES, MAX_MAX_SIDE, MAX_PAYLOAD_BYTES, MIN_MAX_SIDE,
    PROBE_CODEC_LZ4, PROBE_CODEC_RAW, PROBE_DATA_HEADER_LEN, PROBE_MAX_BYTES,
    PROBE_REQUEST_FLAG_ALLOW_COMPRESSION, PROBE_RESULT_BINARY, PROBE_RESULT_COMPRESSED,
    PROBE_RESULT_TRUNCATED, PROBE_SNIFF_BYTES, STREAM_DATA_HEADER_LEN, STREAM_MAX_CREDIT,
    STREAM_RAW_CHUNK_BYTES, STREAM_REQUEST_FLAG_ADAPTIVE, STREAM_REQUEST_FLAG_READ_TO_EOF,
    THUMB_DATA_HEADER_LEN, THUMB_FLAG_CACHE_HIT,
};
use crate::source::{current_effective_uid, open_source, validate_path_bytes};
use crate::source::{read_directory, DirEntryRecord};
use crate::video_probe::probe_video;
use crate::{BUILD_ID, HELPER_VERSION};
use sha2::{Digest, Sha256};

const MAX_WORKER_COUNT: usize = 2;
const MAX_QUEUE: usize = 16;
const PREVIEW_WORKER_COUNT: usize = 2;
const PREVIEW_MAX_QUEUE: usize = 4;
const PROBE_WORKER_COUNT: usize = 2;
const PROBE_MAX_QUEUE: usize = 32;
const STREAM_QUEUED_FRAME_LIMIT: u64 = 128 * 1024;
const MAX_ACTIVE_REQUESTS: usize = 128;
const RECV_TICK: Duration = Duration::from_secs(10);
const WORKER_SHUTDOWN_GRACE: Duration = Duration::from_millis(250);

macro_rules! diag {
    ($($arg:tt)*) => {{
        let _ = writeln!(std::io::stderr(), $($arg)*);
    }};
}

pub struct EngineConfig {
    pub binary_sha256: [u8; 32],
    /// Test-only override for the cache base directory. `None` uses
    /// `${XDG_CACHE_HOME:-$HOME/.cache}` as required in production.
    pub cache_base_override: Option<PathBuf>,
}

struct Job {
    rid: u32,
    request: crate::protocol::ThumbRequest,
    cancel: Arc<AtomicBool>,
    hello: Arc<Hello>,
    cache: Arc<Cache>,
}

struct PreviewJob {
    rid: u32,
    request: ImagePreviewRequest,
    cancel: Arc<AtomicBool>,
    jpeg_quality: u8,
}

struct ProbeJob {
    rid: u32,
    request: ProbeReadRequest,
    cancel: Arc<AtomicBool>,
    timeout_ms: u32,
}

struct StreamJob {
    rid: u32,
    request: StreamReadRequest,
    flow: Arc<StreamFlow>,
    tx: mpsc::Sender<Event>,
}

struct ListDirJob {
    rid: u32,
    request: ListDirRequest,
    cancel: Arc<AtomicBool>,
    tx: mpsc::Sender<Event>,
}

struct VideoProbeJob {
    rid: u32,
    request: VideoProbeRequest,
    cancel: Arc<AtomicBool>,
    timeout_ms: u32,
}

struct ListOutFrame {
    rid: u32,
    payload: Vec<u8>,
    final_frame: bool,
}

struct StreamFlowState {
    available_credit: u64,
    queued_bytes: u64,
    cancelled: bool,
}

struct StreamFlow {
    state: Mutex<StreamFlowState>,
    wake: Condvar,
}

impl StreamFlow {
    fn new() -> Self {
        Self {
            state: Mutex::new(StreamFlowState {
                available_credit: 0,
                queued_bytes: 0,
                cancelled: false,
            }),
            wake: Condvar::new(),
        }
    }

    fn add_credit(&self, bytes: u32) -> Result<(), String> {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        let total = state
            .available_credit
            .checked_add(state.queued_bytes)
            .and_then(|v| v.checked_add(u64::from(bytes)))
            .ok_or_else(|| "stream credit overflow".to_owned())?;
        if total > u64::from(STREAM_MAX_CREDIT) {
            return Err(format!(
                "stream credit would reach {total}, above {STREAM_MAX_CREDIT}"
            ));
        }
        state.available_credit += u64::from(bytes);
        self.wake.notify_all();
        Ok(())
    }

    fn cancel(&self) {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        state.cancelled = true;
        self.wake.notify_all();
    }

    fn is_cancelled(&self) -> bool {
        self.state
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .cancelled
    }

    /// Reserve enough client credit and bounded-event budget for one output
    /// frame. The caller only reads the next file chunk after this succeeds,
    /// so helper memory stays bounded by the negotiated window and at most one
    /// pending stream frame per flow remains in the event channel.
    fn reserve(&self, need: u64) -> Option<u64> {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        loop {
            if state.cancelled {
                return None;
            }
            if state.available_credit >= need
                && state.queued_bytes.saturating_add(need) <= STREAM_QUEUED_FRAME_LIMIT
            {
                state.available_credit -= need;
                state.queued_bytes += need;
                return Some(need);
            }
            state = self.wake.wait(state).unwrap_or_else(|e| e.into_inner());
        }
    }

    fn complete(&self, reserved: u64, unused: u64) {
        let mut state = self.state.lock().unwrap_or_else(|e| e.into_inner());
        state.queued_bytes = state.queued_bytes.saturating_sub(reserved);
        state.available_credit = state.available_credit.saturating_add(unused);
        self.wake.notify_all();
    }
}

struct StreamRuntime {
    flow: Arc<StreamFlow>,
    next_seq: u32,
}

#[derive(Debug)]
enum Outcome {
    Thumb(Thumbnail, bool),
    Error(Status),
}

#[derive(Debug)]
enum PreviewOutcome {
    Image(PreviewImage),
    Error(Status),
}

#[derive(Debug)]
struct ProbeOutcome {
    info: ProbeDataInfo,
    data: Vec<u8>,
}

enum Event {
    Frame(Frame),
    Eof,
    InputError(String),
    WorkerDone {
        rid: u32,
        cancel: Arc<AtomicBool>,
        outcome: Outcome,
    },
    PreviewDone {
        rid: u32,
        cancel: Arc<AtomicBool>,
        outcome: PreviewOutcome,
    },
    ProbeDone {
        rid: u32,
        cancel: Arc<AtomicBool>,
        outcome: Result<ProbeOutcome, Status>,
    },
    StreamFrame {
        rid: u32,
        flow: Arc<StreamFlow>,
        reserved: u64,
        payload: Vec<u8>,
        final_frame: bool,
    },
    ListBatch {
        rid: u32,
        cancel: Arc<AtomicBool>,
        payload: Vec<u8>,
    },
    ListDone {
        rid: u32,
        cancel: Arc<AtomicBool>,
    },
    ListError {
        rid: u32,
        cancel: Arc<AtomicBool>,
        status: Status,
    },
    VideoProbeDone {
        rid: u32,
        cancel: Arc<AtomicBool>,
        outcome: Result<VideoProbeDataInfo, Status>,
    },
}

struct PoolState<T> {
    queue: VecDeque<T>,
    spawned: usize,
    idle: usize,
}

struct PoolShared<T> {
    state: Mutex<PoolState<T>>,
    ready: Condvar,
    stop: AtomicBool,
    tx: mpsc::Sender<Event>,
}

fn thumb_worker_limit_for_cpus(cpus: usize) -> usize {
    if cpus <= 2 {
        1
    } else {
        MAX_WORKER_COUNT
    }
}

fn thumb_worker_limit() -> usize {
    let cpus = thread::available_parallelism()
        .map(|n| n.get())
        .unwrap_or(MAX_WORKER_COUNT);
    thumb_worker_limit_for_cpus(cpus)
}

struct WorkerPool {
    shared: Arc<PoolShared<Job>>,
    max_workers: usize,
    handles: Vec<JoinHandle<()>>,
}

impl WorkerPool {
    fn new(tx: mpsc::Sender<Event>) -> Result<Self, String> {
        let shared = Arc::new(PoolShared {
            state: Mutex::new(PoolState {
                queue: VecDeque::new(),
                spawned: 0,
                idle: 0,
            }),
            ready: Condvar::new(),
            stop: AtomicBool::new(false),
            tx,
        });
        Ok(Self {
            shared,
            max_workers: thumb_worker_limit(),
            handles: Vec::new(),
        })
    }

    fn try_submit(&mut self, job: Job) -> bool {
        let should_spawn = {
            let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
            if state.queue.len() >= MAX_QUEUE {
                return false;
            }
            state.queue.push_back(job);
            let need_thread = state.idle == 0 && state.spawned < self.max_workers;
            if need_thread {
                state.spawned += 1;
            }
            need_thread
        };
        if should_spawn {
            let idx = self.handles.len();
            let worker_shared = Arc::clone(&self.shared);
            match thread::Builder::new()
                .name(format!("lfl-thumb-worker-{idx}"))
                .spawn(move || worker_loop(worker_shared))
            {
                Ok(handle) => {
                    self.handles.push(handle);
                }
                Err(_) => {
                    let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
                    state.spawned = state.spawned.saturating_sub(1);
                    if state.spawned == 0 {
                        let _ = state.queue.pop_back();
                        return false;
                    }
                }
            }
        }
        self.shared.ready.notify_one();
        true
    }

    fn cancel_queued(&self, rid: u32) -> bool {
        let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(position) = state.queue.iter().position(|job| job.rid == rid) {
            state.queue.remove(position);
            true
        } else {
            false
        }
    }

    fn shutdown(self) {
        self.shared.stop.store(true, Ordering::SeqCst);
        self.shared.ready.notify_all();
        wait_handles_bounded(self.handles);
    }
}

fn wait_handles_bounded(handles: Vec<JoinHandle<()>>) {
    if handles.is_empty() {
        return;
    }
    let deadline = Instant::now().checked_add(WORKER_SHUTDOWN_GRACE);
    let mut pending = handles;
    loop {
        let mut still_running = Vec::new();
        for handle in pending {
            if handle.is_finished() {
                let _ = handle.join();
            } else {
                still_running.push(handle);
            }
        }
        if still_running.is_empty() {
            break;
        }
        if deadline.is_some_and(|limit| Instant::now() >= limit) {
            drop(still_running);
            break;
        }
        thread::sleep(Duration::from_millis(5));
        pending = still_running;
    }
}

fn worker_loop(shared: Arc<PoolShared<Job>>) {
    loop {
        let job = {
            let mut state = shared.state.lock().unwrap_or_else(|e| e.into_inner());
            loop {
                if shared.stop.load(Ordering::SeqCst) {
                    return;
                }
                if let Some(job) = state.queue.pop_front() {
                    break job;
                }
                state.idle += 1;
                state = shared.ready.wait(state).unwrap_or_else(|e| e.into_inner());
                state.idle = state.idle.saturating_sub(1);
            }
        };
        if shared.stop.load(Ordering::SeqCst) {
            return;
        }
        if job.cancel.load(Ordering::SeqCst) {
            let _ = shared.tx.send(Event::WorkerDone {
                rid: job.rid,
                cancel: Arc::clone(&job.cancel),
                outcome: Outcome::Error(Status::Canceled),
            });
            continue;
        }
        let outcome = process_job(&job);
        let _ = shared.tx.send(Event::WorkerDone {
            rid: job.rid,
            cancel: Arc::clone(&job.cancel),
            outcome,
        });
    }
}

struct PreviewPool {
    shared: Arc<PoolShared<PreviewJob>>,
    handles: Vec<JoinHandle<()>>,
}

impl PreviewPool {
    fn new(tx: mpsc::Sender<Event>) -> Result<Self, String> {
        let shared = Arc::new(PoolShared {
            state: Mutex::new(PoolState {
                queue: VecDeque::new(),
                spawned: 0,
                idle: 0,
            }),
            ready: Condvar::new(),
            stop: AtomicBool::new(false),
            tx,
        });
        Ok(Self {
            shared,
            handles: Vec::new(),
        })
    }

    fn try_submit(&mut self, job: PreviewJob) -> bool {
        let should_spawn = {
            let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
            if state.queue.len() >= PREVIEW_MAX_QUEUE {
                return false;
            }
            state.queue.push_back(job);
            let need_thread = state.idle == 0 && state.spawned < PREVIEW_WORKER_COUNT;
            if need_thread {
                state.spawned += 1;
            }
            need_thread
        };
        if should_spawn {
            let idx = self.handles.len();
            let worker_shared = Arc::clone(&self.shared);
            match thread::Builder::new()
                .name(format!("lfl-preview-worker-{idx}"))
                .spawn(move || preview_worker_loop(worker_shared))
            {
                Ok(handle) => {
                    self.handles.push(handle);
                }
                Err(_) => {
                    let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
                    state.spawned = state.spawned.saturating_sub(1);
                    if state.spawned == 0 {
                        let _ = state.queue.pop_back();
                        return false;
                    }
                }
            }
        }
        self.shared.ready.notify_one();
        true
    }

    fn cancel_queued(&self, rid: u32) -> bool {
        let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(position) = state.queue.iter().position(|job| job.rid == rid) {
            state.queue.remove(position);
            true
        } else {
            false
        }
    }

    fn shutdown(self) {
        self.shared.stop.store(true, Ordering::SeqCst);
        self.shared.ready.notify_all();
        wait_handles_bounded(self.handles);
    }
}

fn preview_worker_loop(shared: Arc<PoolShared<PreviewJob>>) {
    loop {
        let job = {
            let mut state = shared.state.lock().unwrap_or_else(|e| e.into_inner());
            loop {
                if shared.stop.load(Ordering::SeqCst) {
                    return;
                }
                if let Some(job) = state.queue.pop_front() {
                    break job;
                }
                state.idle += 1;
                state = shared.ready.wait(state).unwrap_or_else(|e| e.into_inner());
                state.idle = state.idle.saturating_sub(1);
            }
        };
        if shared.stop.load(Ordering::SeqCst) {
            return;
        }
        if job.cancel.load(Ordering::SeqCst) {
            let _ = shared.tx.send(Event::PreviewDone {
                rid: job.rid,
                cancel: Arc::clone(&job.cancel),
                outcome: PreviewOutcome::Error(Status::Canceled),
            });
            continue;
        }
        let outcome = process_preview_job(&job);
        let _ = shared.tx.send(Event::PreviewDone {
            rid: job.rid,
            cancel: Arc::clone(&job.cancel),
            outcome,
        });
    }
}

fn process_preview_job(job: &PreviewJob) -> PreviewOutcome {
    let deadline =
        Instant::now().checked_add(Duration::from_millis(u64::from(IMAGE_PREVIEW_TIMEOUT_MS)));
    let mut check = || -> Result<(), Status> {
        if job.cancel.load(Ordering::SeqCst) {
            return Err(Status::Canceled);
        }
        if deadline.is_some_and(|limit| Instant::now() >= limit) {
            return Err(Status::Timeout);
        }
        Ok(())
    };
    if let Err(status) = check() {
        return PreviewOutcome::Error(status);
    }
    let Some(path) = crate::source::validate_path_bytes(&job.request.path_bytes) else {
        return PreviewOutcome::Error(Status::InvalidRequest);
    };
    if job.request.max_side == 0 || job.request.max_side > MAX_IMAGE_PREVIEW_SIDE {
        return PreviewOutcome::Error(Status::InvalidRequest);
    }
    let mut opened = match crate::source::open_source(
        path,
        job.request.source_size,
        job.request.source_mtime_secs,
    ) {
        Ok(opened) => opened,
        Err(status) => return PreviewOutcome::Error(status),
    };
    if let Err(status) = check() {
        return PreviewOutcome::Error(status);
    }
    if opened.size() > MAX_IMAGE_SOURCE_BYTES as u64 {
        return PreviewOutcome::Error(Status::TooLarge);
    }
    let data = match opened.read_bounded(MAX_IMAGE_SOURCE_BYTES as u64, &mut check) {
        Ok(data) => data,
        Err(status) => return PreviewOutcome::Error(status),
    };
    if let Err(status) = check() {
        return PreviewOutcome::Error(status);
    }
    if !opened.is_unchanged() {
        return PreviewOutcome::Error(Status::SourceChanged);
    }
    let image = match process_preview_image_owned(
        data,
        job.request.max_side,
        job.jpeg_quality,
        &mut check,
    ) {
        Ok(image) => image,
        Err(status) => return PreviewOutcome::Error(status),
    };
    if !opened.is_unchanged() {
        return PreviewOutcome::Error(Status::SourceChanged);
    }
    if let Err(status) = check() {
        return PreviewOutcome::Error(status);
    }
    PreviewOutcome::Image(image)
}

struct ProbePool {
    shared: Arc<PoolShared<ProbeJob>>,
    handles: Vec<JoinHandle<()>>,
}

impl ProbePool {
    fn new(tx: mpsc::Sender<Event>) -> Result<Self, String> {
        let shared = Arc::new(PoolShared {
            state: Mutex::new(PoolState {
                queue: VecDeque::new(),
                spawned: 0,
                idle: 0,
            }),
            ready: Condvar::new(),
            stop: AtomicBool::new(false),
            tx,
        });
        Ok(Self {
            shared,
            handles: Vec::new(),
        })
    }

    fn try_submit(&mut self, job: ProbeJob) -> bool {
        let should_spawn = {
            let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
            if state.queue.len() >= PROBE_MAX_QUEUE {
                return false;
            }
            state.queue.push_back(job);
            let need_thread = state.idle == 0 && state.spawned < PROBE_WORKER_COUNT;
            if need_thread {
                state.spawned += 1;
            }
            need_thread
        };
        if should_spawn {
            let idx = self.handles.len();
            let worker_shared = Arc::clone(&self.shared);
            match thread::Builder::new()
                .name(format!("lfl-probe-worker-{idx}"))
                .spawn(move || probe_worker_loop(worker_shared))
            {
                Ok(handle) => {
                    self.handles.push(handle);
                }
                Err(_) => {
                    let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
                    state.spawned = state.spawned.saturating_sub(1);
                    if state.spawned == 0 {
                        let _ = state.queue.pop_back();
                        return false;
                    }
                }
            }
        }
        self.shared.ready.notify_one();
        true
    }

    fn cancel_queued(&self, rid: u32) -> bool {
        let mut state = self.shared.state.lock().unwrap_or_else(|e| e.into_inner());
        if let Some(position) = state.queue.iter().position(|job| job.rid == rid) {
            state.queue.remove(position);
            true
        } else {
            false
        }
    }

    fn shutdown(self) {
        self.shared.stop.store(true, Ordering::SeqCst);
        self.shared.ready.notify_all();
        wait_handles_bounded(self.handles);
    }
}

fn probe_worker_loop(shared: Arc<PoolShared<ProbeJob>>) {
    loop {
        let job = {
            let mut state = shared.state.lock().unwrap_or_else(|e| e.into_inner());
            loop {
                if shared.stop.load(Ordering::SeqCst) {
                    return;
                }
                if let Some(job) = state.queue.pop_front() {
                    break job;
                }
                state.idle += 1;
                state = shared.ready.wait(state).unwrap_or_else(|e| e.into_inner());
                state.idle = state.idle.saturating_sub(1);
            }
        };
        if shared.stop.load(Ordering::SeqCst) {
            return;
        }
        let outcome = if job.cancel.load(Ordering::SeqCst) {
            Err(Status::Canceled)
        } else {
            process_probe_job(&job)
        };
        let _ = shared.tx.send(Event::ProbeDone {
            rid: job.rid,
            cancel: Arc::clone(&job.cancel),
            outcome,
        });
    }
}

fn process_probe_job(job: &ProbeJob) -> Result<ProbeOutcome, Status> {
    let deadline = Instant::now().checked_add(Duration::from_millis(u64::from(job.timeout_ms)));
    let mut check = || -> Result<(), Status> {
        if job.cancel.load(Ordering::SeqCst) {
            return Err(Status::Canceled);
        }
        if deadline.is_some_and(|limit| Instant::now() >= limit) {
            return Err(Status::Timeout);
        }
        Ok(())
    };
    check()?;
    let Some(path) = validate_path_bytes(&job.request.path_bytes) else {
        return Err(Status::InvalidRequest);
    };
    let mut opened = open_source(path, job.request.source_size, job.request.source_mtime_secs)?;
    let file_size = opened.size();
    let sniff_len = usize::try_from(file_size.min(PROBE_SNIFF_BYTES as u64)).unwrap_or(0);
    let mut raw = opened.read_prefix_exact(sniff_len, &mut check)?;
    if looks_binary(&raw) {
        if !opened.is_unchanged() {
            return Err(Status::SourceChanged);
        }
        check()?;
        return Ok(ProbeOutcome {
            info: ProbeDataInfo {
                status: Status::Ok,
                flags: PROBE_RESULT_BINARY,
                codec: PROBE_CODEC_RAW,
                file_size,
                bytes_read: raw.len() as u32,
                raw_len: 0,
                total_len: 0,
                offset: 0,
            },
            data: Vec::new(),
        });
    }
    let content_len = usize::try_from(file_size.min(PROBE_MAX_BYTES as u64)).unwrap_or(0);
    if content_len > raw.len() {
        raw.extend_from_slice(&opened.read_prefix_exact(content_len - raw.len(), &mut check)?);
    }
    if !opened.is_unchanged() {
        return Err(Status::SourceChanged);
    }
    check()?;
    let bytes_read = raw.len();
    let mut flags = 0u8;
    if file_size > PROBE_MAX_BYTES as u64 && bytes_read == PROBE_MAX_BYTES {
        flags |= PROBE_RESULT_TRUNCATED;
    }
    let mut codec = PROBE_CODEC_RAW;
    let encoded = if job.request.flags & PROBE_REQUEST_FLAG_ALLOW_COMPRESSION != 0 && bytes_read >= 64
    {
        let compressed = lz4_compress(&raw);
        if compressed.len() + 16 < raw.len() && compressed.len() <= PROBE_MAX_BYTES {
            codec = PROBE_CODEC_LZ4;
            flags |= PROBE_RESULT_COMPRESSED;
            compressed
        } else {
            raw
        }
    } else {
        raw
    };
    if encoded.len() > PROBE_MAX_BYTES || bytes_read > PROBE_MAX_BYTES {
        return Err(Status::TooLarge);
    }
    Ok(ProbeOutcome {
        info: ProbeDataInfo {
            status: Status::Ok,
            flags,
            codec,
            file_size,
            bytes_read: bytes_read as u32,
            raw_len: bytes_read as u32,
            total_len: encoded.len() as u32,
            offset: 0,
        },
        data: encoded,
    })
}

fn stream_worker_loop(job: StreamJob) {
    let rid = job.rid;
    let flow = Arc::clone(&job.flow);
    match stream_copy(&job) {
        Ok(()) | Err(Status::Canceled) => {}
        Err(status) => {
            if let Some(reserved) = flow.reserve(u64::from(STREAM_DATA_HEADER_LEN as u32)) {
                let info = StreamDataInfo::error(status).unwrap_or(StreamDataInfo {
                    status: Status::IoError,
                    codec: 0,
                    flags: 0,
                    raw_offset: 0,
                    raw_len: 0,
                    data_len: 0,
                    sha256: [0u8; 32],
                });
                let payload = info.encode().to_vec();
                let _ = job.tx.send(Event::StreamFrame {
                    rid,
                    flow: Arc::clone(&flow),
                    reserved,
                    payload,
                    final_frame: true,
                });
            }
        }
    }
}

fn emit_stream_frame(
    job: &StreamJob,
    reserved: u64,
    payload: Vec<u8>,
    final_frame: bool,
) -> Result<(), Status> {
    job.tx
        .send(Event::StreamFrame {
            rid: job.rid,
            flow: Arc::clone(&job.flow),
            reserved,
            payload,
            final_frame,
        })
        .map_err(|_| Status::Canceled)
}

fn stream_copy(job: &StreamJob) -> Result<(), Status> {
    let flow = &job.flow;
    let mut check = || -> Result<(), Status> {
        if flow.is_cancelled() {
            Err(Status::Canceled)
        } else {
            Ok(())
        }
    };
    check()?;
    let Some(path) = validate_path_bytes(&job.request.path_bytes) else {
        return Err(Status::InvalidRequest);
    };
    if job.request.flags & !(STREAM_REQUEST_FLAG_ADAPTIVE | STREAM_REQUEST_FLAG_READ_TO_EOF) != 0 {
        return Err(Status::InvalidRequest);
    }
    let mut opened = open_source(path, job.request.source_size, job.request.source_mtime_secs)?;
    let file_size = opened.size();
    let read_to_eof = job.request.flags & STREAM_REQUEST_FLAG_READ_TO_EOF != 0;
    let mut cursor = job.request.offset;
    let target_end = if read_to_eof {
        file_size
    } else {
        job.request
            .offset
            .saturating_add(job.request.length)
            .min(file_size)
    };
    if cursor < target_end {
        opened.seek_to(cursor, &mut check)?;
    }
    let mut hasher = Sha256::new();
    let mut adaptive = job.request.flags & STREAM_REQUEST_FLAG_ADAPTIVE != 0;
    let mut compressor = adaptive.then(Lz4Compressor::new);
    let mut raw_buf = Vec::new();
    let mut comp_buf = Vec::new();
    while cursor < target_end {
        check()?;
        let remaining = target_end - cursor;
        let raw_len = usize::try_from(remaining.min(STREAM_RAW_CHUNK_BYTES as u64)).unwrap_or(0);
        if raw_len == 0 {
            break;
        }
        // Reserve client credit before reading so helper memory stays bounded
        // by the negotiated window even when the link stalls.
        let need_reserve = (STREAM_DATA_HEADER_LEN + raw_len) as u64;
        let Some(reserved) = flow.reserve(need_reserve) else {
            return Err(Status::Canceled);
        };
        let payload = if adaptive {
            raw_buf.resize(raw_len, 0);
            if let Err(status) = opened.read_exact_into(&mut raw_buf, &mut check) {
                flow.complete(reserved, reserved);
                return Err(status);
            }
            hasher.update(&raw_buf);
            let mut codec = PROBE_CODEC_RAW;
            let mut wire: &[u8] = &raw_buf;
            let mut drop_adaptive = false;
            if let Some(comp) = compressor.as_mut() {
                comp.compress_into(&raw_buf, &mut comp_buf);
                if comp_buf.len().saturating_mul(10) < raw_len.saturating_mul(9)
                    && STREAM_DATA_HEADER_LEN + comp_buf.len() <= MAX_PAYLOAD_BYTES
                {
                    wire = &comp_buf;
                    codec = PROBE_CODEC_LZ4;
                } else {
                    drop_adaptive = true;
                }
            }
            let info = StreamDataInfo::data(codec, cursor, raw_len as u32, wire.len() as u32);
            let mut payload = Vec::with_capacity(STREAM_DATA_HEADER_LEN + wire.len());
            payload.extend_from_slice(&info.encode());
            payload.extend_from_slice(wire);
            if drop_adaptive {
                adaptive = false;
                compressor = None;
                raw_buf = Vec::new();
                comp_buf = Vec::new();
            }
            payload
        } else {
            // Non-adaptive fast path: read straight into the outbound frame
            // payload after the 56-byte header with zero extra copy.
            let mut payload = vec![0u8; STREAM_DATA_HEADER_LEN + raw_len];
            if let Err(status) =
                opened.read_exact_into(&mut payload[STREAM_DATA_HEADER_LEN..], &mut check)
            {
                flow.complete(reserved, reserved);
                return Err(status);
            }
            hasher.update(&payload[STREAM_DATA_HEADER_LEN..]);
            let info =
                StreamDataInfo::data(PROBE_CODEC_RAW, cursor, raw_len as u32, raw_len as u32);
            payload[..STREAM_DATA_HEADER_LEN].copy_from_slice(&info.encode());
            payload
        };
        if let Err(status) = emit_stream_frame(job, reserved, payload, false) {
            flow.complete(reserved, 0);
            return Err(status);
        }
        cursor += raw_len as u64;
    }
    check()?;
    if !opened.is_unchanged() {
        return Err(Status::SourceChanged);
    }
    let digest: [u8; 32] = hasher.finalize().into();
    let reserved = STREAM_DATA_HEADER_LEN as u64;
    let Some(reserved) = flow.reserve(reserved) else {
        return Err(Status::Canceled);
    };
    let payload = StreamDataInfo::eof(cursor, digest).encode().to_vec();
    emit_stream_frame(job, reserved, payload, true)?;
    Ok(())
}

fn encode_dir_batch_frame(entries: &[DirEntryRecord]) -> Vec<u8> {
    let data_len: usize = entries.iter().map(|entry| 28 + entry.name.len()).sum();
    let mut out = Vec::with_capacity(LIST_DIR_DATA_HEADER_LEN + data_len);
    let info = ListDirDataInfo {
        status: Status::Ok,
        flags: 0,
        entry_count: entries.len() as u32,
        data_len: data_len as u32,
    };
    out.extend_from_slice(&info.encode());
    for entry in entries {
        let name = entry.name.as_bytes();
        out.extend_from_slice(&(name.len() as u16).to_le_bytes());
        out.push(entry.kind);
        out.push(0);
        out.extend_from_slice(&entry.size.to_le_bytes());
        out.extend_from_slice(&entry.mtime_secs.to_le_bytes());
        out.extend_from_slice(&entry.mtime_nsec.to_le_bytes());
        out.extend_from_slice(&entry.mode.to_le_bytes());
        out.extend_from_slice(name);
    }
    out
}

fn list_dir_worker_loop(job: ListDirJob) {
    let Some(path) = validate_path_bytes(&job.request.path_bytes) else {
        let _ = job.tx.send(Event::ListError {
            rid: job.rid,
            cancel: Arc::clone(&job.cancel),
            status: Status::InvalidRequest,
        });
        return;
    };
    let cancel = Arc::clone(&job.cancel);
    let result = read_directory(
        path,
        || {
            if job.cancel.load(Ordering::SeqCst) {
                Err(Status::Canceled)
            } else {
                Ok(())
            }
        },
        |entries| {
            if job.cancel.load(Ordering::SeqCst) {
                return Err(Status::Canceled);
            }
            let payload = encode_dir_batch_frame(&entries);
            job.tx
                .send(Event::ListBatch {
                    rid: job.rid,
                    cancel: Arc::clone(&job.cancel),
                    payload,
                })
                .map_err(|_| Status::Canceled)
        },
    );
    match result {
        Ok(()) => {
            let _ = job.tx.send(Event::ListDone {
                rid: job.rid,
                cancel,
            });
        }
        Err(Status::Canceled) => {}
        Err(status) => {
            let _ = job.tx.send(Event::ListError {
                rid: job.rid,
                cancel,
                status,
            });
        }
    }
}

fn video_probe_worker_loop(job: VideoProbeJob, tx: mpsc::Sender<Event>) {
    let outcome = process_video_probe_job(&job);
    let _ = tx.send(Event::VideoProbeDone {
        rid: job.rid,
        cancel: job.cancel,
        outcome,
    });
}

fn process_video_probe_job(job: &VideoProbeJob) -> Result<VideoProbeDataInfo, Status> {
    let deadline = Instant::now().checked_add(Duration::from_millis(u64::from(job.timeout_ms)));
    let mut check = || -> Result<(), Status> {
        if job.cancel.load(Ordering::SeqCst) {
            return Err(Status::Canceled);
        }
        if deadline.is_some_and(|limit| Instant::now() >= limit) {
            return Err(Status::Timeout);
        }
        Ok(())
    };
    check()?;
    let Some(path) = validate_path_bytes(&job.request.path_bytes) else {
        return Err(Status::InvalidRequest);
    };
    let mut opened = open_source(path, job.request.source_size, job.request.source_mtime_secs)?;
    let file_size = opened.size();
    let info = probe_video(&mut opened, file_size, &mut check)?;
    check()?;
    if !opened.is_unchanged() {
        return Err(Status::SourceChanged);
    }
    Ok(info)
}

fn process_job(job: &Job) -> Outcome {
    let deadline =
        Instant::now().checked_add(Duration::from_millis(job.hello.request_timeout_ms as u64));
    let mut check = || -> Result<(), Status> {
        if job.cancel.load(Ordering::SeqCst) {
            return Err(Status::Canceled);
        }
        if deadline.is_some_and(|limit| Instant::now() >= limit) {
            return Err(Status::Timeout);
        }
        Ok(())
    };
    if let Err(status) = check() {
        return Outcome::Error(status);
    }
    let Some(path) = validate_path_bytes(&job.request.path_bytes) else {
        return Outcome::Error(Status::InvalidRequest);
    };
    if !(MIN_MAX_SIDE..=MAX_MAX_SIDE).contains(&job.request.max_side)
        || job.request.max_side > job.hello.max_side
    {
        return Outcome::Error(Status::InvalidRequest);
    }
    let mut opened = match open_source(path, job.request.source_size, job.request.source_mtime_secs)
    {
        Ok(opened) => opened,
        Err(status) => return Outcome::Error(status),
    };
    if let Err(status) = check() {
        return Outcome::Error(status);
    }
    if opened.size() > job.hello.source_max_bytes {
        return Outcome::Error(Status::TooLarge);
    }
    let identity = opened.identity;
    let key = cache_key(
        CACHE_SPEC_VERSION,
        job.request.max_side,
        job.hello.jpeg_quality,
        &job.request.path_bytes,
        &identity,
    );

    if let Some(cached) = job.cache.lookup(&key, &identity) {
        if let Err(status) = check() {
            return Outcome::Error(status);
        }
        if !opened.is_unchanged() {
            return Outcome::Error(Status::SourceChanged);
        }
        if let Err(status) = check() {
            return Outcome::Error(status);
        }
        return Outcome::Thumb(
            Thumbnail {
                format: cached.format,
                width: cached.width,
                height: cached.height,
                data: cached.data,
                sha256: cached.sha256,
            },
            true,
        );
    }

    if let Err(status) = check() {
        return Outcome::Error(status);
    }
    let data = match opened.read_bounded(job.hello.source_max_bytes, &mut check) {
        Ok(data) => data,
        Err(status) => return Outcome::Error(status),
    };
    if let Err(status) = check() {
        return Outcome::Error(status);
    }
    if !opened.is_unchanged() {
        return Outcome::Error(Status::SourceChanged);
    }
    if let Err(status) = check() {
        return Outcome::Error(status);
    }
    let thumb = match process_image_owned(
        data,
        job.request.max_side,
        job.hello.jpeg_quality,
        job.hello.source_max_pixels,
        &mut check,
    ) {
        Ok(thumb) => thumb,
        Err(status) => return Outcome::Error(status),
    };
    if !opened.is_unchanged() {
        return Outcome::Error(Status::SourceChanged);
    }
    if let Err(status) = check() {
        return Outcome::Error(status);
    }
    // Store only after the source identity was re-verified after decode and
    // encoding. Reuse the already-computed SHA-256 digest.
    job.cache.store_with_digest(
        &key,
        &identity,
        thumb.format,
        thumb.width,
        thumb.height,
        &thumb.data,
        thumb.sha256,
    );
    if let Err(status) = check() {
        return Outcome::Error(status);
    }
    if !opened.is_unchanged() {
        // Never return an old thumbnail after the source changed during the
        // final cache write window.
        job.cache.invalidate(&key);
        return Outcome::Error(Status::SourceChanged);
    }
    Outcome::Thumb(thumb, false)
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Phase {
    Pending,
    Sending,
}

struct ActiveRequest {
    cancel: Arc<AtomicBool>,
    phase: Phase,
}

struct PreparedResult {
    header: PreparedHeader,
    data: Vec<u8>,
    offset: usize,
    next_seq: u32,
}

enum PreparedHeader {
    Thumb(ThumbDataInfo),
    Image(ImagePreviewDataInfo),
    Probe(ProbeDataInfo),
    Video(VideoProbeDataInfo),
}

impl PreparedHeader {
    fn status(&self) -> Status {
        match self {
            Self::Thumb(info) => info.status,
            Self::Image(info) => info.status,
            Self::Probe(info) => info.status,
            Self::Video(info) => info.status,
        }
    }

    fn header_len(&self) -> usize {
        match self {
            Self::Thumb(_) => THUMB_DATA_HEADER_LEN,
            Self::Image(_) => IMAGE_PREVIEW_DATA_HEADER_LEN,
            Self::Probe(_) => PROBE_DATA_HEADER_LEN,
            Self::Video(info) => info.encode().len(),
        }
    }

    fn frame_type(&self) -> FrameType {
        match self {
            Self::Thumb(_) => FrameType::ThumbData,
            Self::Image(_) => FrameType::ImagePreviewData,
            Self::Probe(_) => FrameType::ProbeReadData,
            Self::Video(_) => FrameType::VideoProbeData,
        }
    }
}

impl PreparedResult {
    fn success(thumb: Thumbnail, cache_hit: bool) -> Self {
        let info = ThumbDataInfo {
            status: Status::Ok,
            format: thumb.format,
            width: thumb.width,
            height: thumb.height,
            flags: if cache_hit { THUMB_FLAG_CACHE_HIT } else { 0 },
            total_len: thumb.data.len() as u32,
            offset: 0,
            sha256: thumb.sha256,
        };
        Self {
            header: PreparedHeader::Thumb(info),
            data: thumb.data,
            offset: 0,
            next_seq: 0,
        }
    }

    fn error(status: Status) -> Self {
        let info = ThumbDataInfo::error(status).unwrap_or(ThumbDataInfo {
            status: Status::IoError,
            format: crate::protocol::ThumbFormat::None,
            width: 0,
            height: 0,
            flags: 0,
            total_len: 0,
            offset: 0,
            sha256: [0u8; 32],
        });
        Self {
            header: PreparedHeader::Thumb(info),
            data: Vec::new(),
            offset: 0,
            next_seq: 0,
        }
    }

    fn preview(image: PreviewImage) -> Self {
        let thumb = image.thumbnail;
        let info = ImagePreviewDataInfo {
            status: Status::Ok,
            format: thumb.format,
            width: thumb.width,
            height: thumb.height,
            flags: 0,
            orig_width: image.orig_width,
            orig_height: image.orig_height,
            total_len: thumb.data.len() as u32,
            offset: 0,
            sha256: thumb.sha256,
        };
        Self {
            header: PreparedHeader::Image(info),
            data: thumb.data,
            offset: 0,
            next_seq: 0,
        }
    }

    fn preview_error(status: Status) -> Self {
        let info = ImagePreviewDataInfo::error(status).unwrap_or(ImagePreviewDataInfo {
            status: Status::IoError,
            format: crate::protocol::ThumbFormat::None,
            width: 0,
            height: 0,
            flags: 0,
            orig_width: 0,
            orig_height: 0,
            total_len: 0,
            offset: 0,
            sha256: [0u8; 32],
        });
        Self {
            header: PreparedHeader::Image(info),
            data: Vec::new(),
            offset: 0,
            next_seq: 0,
        }
    }

    fn probe(outcome: ProbeOutcome) -> Self {
        Self {
            header: PreparedHeader::Probe(outcome.info),
            data: outcome.data,
            offset: 0,
            next_seq: 0,
        }
    }

    fn probe_error(status: Status) -> Self {
        let info = ProbeDataInfo::error(status).unwrap_or(ProbeDataInfo {
            status: Status::IoError,
            flags: 0,
            codec: PROBE_CODEC_RAW,
            file_size: 0,
            bytes_read: 0,
            raw_len: 0,
            total_len: 0,
            offset: 0,
        });
        Self {
            header: PreparedHeader::Probe(info),
            data: Vec::new(),
            offset: 0,
            next_seq: 0,
        }
    }

    fn video(info: VideoProbeDataInfo) -> Self {
        Self {
            header: PreparedHeader::Video(info),
            data: Vec::new(),
            offset: 0,
            next_seq: 0,
        }
    }

    fn video_error(status: Status) -> Self {
        Self::video(VideoProbeDataInfo {
            status,
            container: 0,
            flags: 0,
            video_codec: String::new(),
            audio_codec: String::new(),
            moov_offset: 0,
            moov_length: 0,
        })
    }
}

struct Connection<W: Write> {
    writer: BufWriter<W>,
    tx: mpsc::Sender<Event>,
    binary_sha256: [u8; 32],
    cache_base_override: Option<PathBuf>,
    hello: Option<Arc<Hello>>,
    cache: Option<Arc<Cache>>,
    outstanding_credit: u64,
    active: HashMap<u32, ActiveRequest>,
    prepared: HashMap<u32, PreparedResult>,
    ready_order: Vec<(u32, u8)>,
    pool: WorkerPool,
    preview_pool: PreviewPool,
    probe_pool: ProbePool,
    streams: HashMap<u32, StreamRuntime>,
    stream_handles: Vec<JoinHandle<()>>,
    lists: HashMap<u32, u32>,
    list_outputs: VecDeque<ListOutFrame>,
    list_handles: Vec<JoinHandle<()>>,
    video_handles: Vec<JoinHandle<()>>,
}

impl<W: Write> Connection<W> {
    fn new(
        writer: W,
        binary_sha256: [u8; 32],
        cache_base_override: Option<PathBuf>,
        tx: mpsc::Sender<Event>,
    ) -> Result<Self, String> {
        let pool = WorkerPool::new(tx.clone())?;
        let preview_pool = PreviewPool::new(tx.clone())?;
        let probe_pool = ProbePool::new(tx.clone())?;
        Ok(Self {
            writer: BufWriter::with_capacity(65_536, writer),
            tx,
            binary_sha256,
            cache_base_override,
            hello: None,
            cache: None,
            outstanding_credit: 0,
            active: HashMap::new(),
            prepared: HashMap::new(),
            ready_order: Vec::new(),
            pool,
            preview_pool,
            probe_pool,
            streams: HashMap::new(),
            stream_handles: Vec::new(),
            lists: HashMap::new(),
            list_outputs: VecDeque::new(),
            list_handles: Vec::new(),
            video_handles: Vec::new(),
        })
    }

    fn send_frame(
        &mut self,
        typ: FrameType,
        rid: u32,
        seq: u32,
        payload: &[u8],
    ) -> Result<(), String> {
        write_frame(&mut self.writer, typ, rid, seq, payload)
            .map_err(|e| format!("stdout write failed: {e}"))?;
        self.writer
            .flush()
            .map_err(|e| format!("stdout flush failed: {e}"))
    }

    fn send_error_frame_best_effort(&mut self, message: &str) {
        let payload = encode_error_payload(1, message);
        let _ = write_frame(&mut self.writer, FrameType::Error, 0, 0, &payload);
        let _ = self.writer.flush();
    }

    fn flush_outputs(&mut self) -> Result<(), String> {
        while let Some(index) = self
            .ready_order
            .iter()
            .enumerate()
            .min_by_key(|(_, (_, priority))| *priority)
            .map(|(index, _)| index)
        {
            let (rid, _) = self.ready_order[index];
            let Some(prep) = self.prepared.get(&rid) else {
                self.ready_order.remove(index);
                continue;
            };
            let remaining = prep.data.len().saturating_sub(prep.offset);
            let header_len = prep.header.header_len();
            let frame_type = prep.header.frame_type();
            let status = prep.header.status();
            let max_chunk = MAX_PAYLOAD_BYTES - header_len;
            let chunk_len = if status == Status::Ok {
                let credit_chunk = (self.outstanding_credit as usize).saturating_sub(header_len);
                remaining.min(max_chunk).min(credit_chunk)
            } else {
                0
            };
            // A success frame must carry at least one byte of payload; an
            // empty chunk would make no progress and loop forever. Error
            // frames still need their 48-byte header covered by credit.
            if status == Status::Ok && remaining > 0 && chunk_len == 0 {
                break;
            }
            let payload_len = header_len + chunk_len;
            if payload_len as u64 > self.outstanding_credit {
                break;
            }
            let seq = prep.next_seq;
            let body = if chunk_len > 0 {
                &prep.data[prep.offset..prep.offset + chunk_len]
            } else {
                &[]
            };
            let send_res = match &prep.header {
                PreparedHeader::Thumb(info) => {
                    let mut info = *info;
                    info.offset = prep.offset as u32;
                    let hdr = info.encode();
                    write_frame_parts(&mut self.writer, frame_type, rid, seq, &hdr, body)
                }
                PreparedHeader::Image(info) => {
                    let mut info = *info;
                    info.offset = prep.offset as u32;
                    let hdr = info.encode();
                    write_frame_parts(&mut self.writer, frame_type, rid, seq, &hdr, body)
                }
                PreparedHeader::Probe(info) => {
                    let mut info = *info;
                    info.offset = prep.offset as u32;
                    let hdr = info.encode();
                    write_frame_parts(&mut self.writer, frame_type, rid, seq, &hdr, body)
                }
                PreparedHeader::Video(info) => {
                    let hdr = info.encode();
                    write_frame_parts(&mut self.writer, frame_type, rid, seq, &hdr, body)
                }
            };
            send_res.map_err(|e| format!("stdout write failed: {e}"))?;
            self.writer
                .flush()
                .map_err(|e| format!("stdout flush failed: {e}"))?;
            self.outstanding_credit -= payload_len as u64;

            let finished = {
                let Some(prep) = self.prepared.get_mut(&rid) else {
                    self.ready_order.remove(index);
                    break;
                };
                prep.offset += chunk_len;
                prep.next_seq = prep.next_seq.wrapping_add(1);
                prep.header.status() != Status::Ok || prep.offset >= prep.data.len()
            };
            if finished {
                self.ready_order.remove(index);
                self.prepared.remove(&rid);
                self.active.remove(&rid);
            }
        }
        self.flush_list_outputs()
    }

    fn flush_list_outputs(&mut self) -> Result<(), String> {
        loop {
            let Some(front) = self.list_outputs.front() else {
                return Ok(());
            };
            let rid = front.rid;
            if !self.lists.contains_key(&rid) {
                self.list_outputs.pop_front();
                continue;
            }
            let needed = front.payload.len() as u64;
            if needed > self.outstanding_credit {
                return Ok(());
            }
            let Some(front) = self.list_outputs.pop_front() else {
                return Ok(());
            };
            let final_frame = front.final_frame;
            let Some(seq) = self.lists.get_mut(&rid).map(|next| {
                let current = *next;
                *next = next.wrapping_add(1);
                current
            }) else {
                continue;
            };
            self.send_frame(FrameType::ListDirData, rid, seq, &front.payload)?;
            self.outstanding_credit -= needed;
            if final_frame {
                self.lists.remove(&rid);
                self.active.remove(&rid);
            }
        }
    }

    fn enqueue_error(&mut self, rid: u32, status: Status) -> Result<(), String> {
        let cancel = Arc::new(AtomicBool::new(false));
        self.active.insert(
            rid,
            ActiveRequest {
                cancel,
                phase: Phase::Sending,
            },
        );
        self.prepared.insert(rid, PreparedResult::error(status));
        self.ready_order.push((rid, 0));
        self.flush_outputs()
    }

    fn enqueue_preview_error(&mut self, rid: u32, status: Status) -> Result<(), String> {
        let cancel = Arc::new(AtomicBool::new(false));
        self.active.insert(
            rid,
            ActiveRequest {
                cancel,
                phase: Phase::Sending,
            },
        );
        self.prepared
            .insert(rid, PreparedResult::preview_error(status));
        self.ready_order.push((rid, 1));
        self.flush_outputs()
    }

    fn enqueue_probe_error(&mut self, rid: u32, status: Status) -> Result<(), String> {
        let cancel = Arc::new(AtomicBool::new(false));
        self.active.insert(
            rid,
            ActiveRequest {
                cancel,
                phase: Phase::Sending,
            },
        );
        self.prepared
            .insert(rid, PreparedResult::probe_error(status));
        self.ready_order.push((rid, 0));
        self.flush_outputs()
    }

    fn enqueue_video_error(&mut self, rid: u32, status: Status) -> Result<(), String> {
        let cancel = Arc::new(AtomicBool::new(false));
        self.active.insert(
            rid,
            ActiveRequest {
                cancel,
                phase: Phase::Sending,
            },
        );
        self.prepared
            .insert(rid, PreparedResult::video_error(status));
        self.ready_order.push((rid, 0));
        self.flush_outputs()
    }

    fn handle_message(&mut self, rid: u32, message: ClientMessage) -> Result<bool, String> {
        if !matches!(message, ClientMessage::Hello(_)) && self.hello.is_none() {
            return Err("first client frame must be Hello".into());
        }
        match message {
            ClientMessage::Hello(hello) => {
                if self.hello.is_some() {
                    return Err("duplicate Hello frame".into());
                }
                let config = CacheConfig {
                    max_bytes: hello.cache_max_bytes,
                    ttl_secs: hello.cache_ttl_secs,
                };
                let cache = if let Some(base) = self.cache_base_override.clone() {
                    Cache::open_at(base, config)
                } else {
                    Cache::from_env(config)
                };
                let cache = Arc::new(cache);
                let stats = cache.stats();
                let ack = HelloAck {
                    protocol: crate::protocol::PROTOCOL_VERSION,
                    capabilities: ALL_CAPABILITIES,
                    uid: current_effective_uid(),
                    cache_enabled: stats.enabled,
                    cache_safe: stats.safe,
                    binary_sha256: self.binary_sha256,
                    version: HELPER_VERSION.to_owned(),
                    build_id: BUILD_ID.to_owned(),
                };
                let payload = ack
                    .encode()
                    .map_err(|_| "failed to encode HelloAck".to_owned())?;
                self.cache = Some(cache);
                self.hello = Some(Arc::new(hello));
                self.send_frame(FrameType::HelloAck, 0, 0, &payload)?;
                Ok(false)
            }
            ClientMessage::Credit(bytes) => {
                let new_credit = self
                    .outstanding_credit
                    .checked_add(u64::from(bytes))
                    .ok_or_else(|| "outstanding credit overflow".to_owned())?;
                if new_credit > u64::from(MAX_CREDIT) {
                    return Err(format!(
                        "Credit would raise outstanding credit to {new_credit}, above {MAX_CREDIT}"
                    ));
                }
                self.outstanding_credit = new_credit;
                self.flush_outputs()?;
                Ok(false)
            }
            ClientMessage::ThumbRequest(request) => {
                let Some(hello) = self.hello.as_ref().map(Arc::clone) else {
                    return Err("missing handshake".into());
                };
                if self.active.contains_key(&rid) {
                    return Err(format!("duplicate active request id {rid}"));
                }
                if self.active.len() >= MAX_ACTIVE_REQUESTS {
                    return Err(format!(
                        "too many active requests (> {MAX_ACTIVE_REQUESTS})"
                    ));
                }
                let valid_path = validate_path_bytes(&request.path_bytes).is_some();
                let valid_side = (MIN_MAX_SIDE..=MAX_MAX_SIDE).contains(&request.max_side)
                    && request.max_side <= hello.max_side;
                if !valid_path || !valid_side {
                    self.enqueue_error(rid, Status::InvalidRequest)?;
                    return Ok(false);
                }
                let cancel = Arc::new(AtomicBool::new(false));
                let Some(cache) = self.cache.as_ref().map(Arc::clone) else {
                    return Err("missing cache after handshake".into());
                };
                let job = Job {
                    rid,
                    request,
                    cancel: Arc::clone(&cancel),
                    hello,
                    cache,
                };
                if self.pool.try_submit(job) {
                    self.active.insert(
                        rid,
                        ActiveRequest {
                            cancel,
                            phase: Phase::Pending,
                        },
                    );
                } else {
                    self.enqueue_error(rid, Status::Busy)?;
                }
                Ok(false)
            }
            ClientMessage::ImagePreviewRequest(request) => {
                let Some(hello) = self.hello.as_ref().map(Arc::clone) else {
                    return Err("missing handshake".into());
                };
                if self.active.contains_key(&rid) {
                    return Err(format!("duplicate active request id {rid}"));
                }
                if self.active.len() >= MAX_ACTIVE_REQUESTS {
                    return Err(format!(
                        "too many active requests (> {MAX_ACTIVE_REQUESTS})"
                    ));
                }
                let valid_path = validate_path_bytes(&request.path_bytes).is_some();
                if !valid_path || request.max_side == 0 || request.max_side > MAX_IMAGE_PREVIEW_SIDE
                {
                    self.enqueue_preview_error(rid, Status::InvalidRequest)?;
                    return Ok(false);
                }
                let cancel = Arc::new(AtomicBool::new(false));
                let job = PreviewJob {
                    rid,
                    request,
                    cancel: Arc::clone(&cancel),
                    jpeg_quality: hello.jpeg_quality,
                };
                if self.preview_pool.try_submit(job) {
                    self.active.insert(
                        rid,
                        ActiveRequest {
                            cancel,
                            phase: Phase::Pending,
                        },
                    );
                } else {
                    self.enqueue_preview_error(rid, Status::Busy)?;
                }
                Ok(false)
            }
            ClientMessage::ProbeReadRequest(request) => {
                let Some(hello) = self.hello.as_ref().map(Arc::clone) else {
                    return Err("missing handshake".into());
                };
                if self.active.contains_key(&rid) {
                    return Err(format!("duplicate active request id {rid}"));
                }
                if self.active.len() >= MAX_ACTIVE_REQUESTS {
                    return Err(format!(
                        "too many active requests (> {MAX_ACTIVE_REQUESTS})"
                    ));
                }
                if validate_path_bytes(&request.path_bytes).is_none() {
                    self.enqueue_probe_error(rid, Status::InvalidRequest)?;
                    return Ok(false);
                }
                let cancel = Arc::new(AtomicBool::new(false));
                let job = ProbeJob {
                    rid,
                    request,
                    cancel: Arc::clone(&cancel),
                    timeout_ms: hello.request_timeout_ms,
                };
                if self.probe_pool.try_submit(job) {
                    self.active.insert(
                        rid,
                        ActiveRequest {
                            cancel,
                            phase: Phase::Pending,
                        },
                    );
                } else {
                    self.enqueue_probe_error(rid, Status::Busy)?;
                }
                Ok(false)
            }
            ClientMessage::StreamReadRequest(request) => {
                if self.active.contains_key(&rid) {
                    return Err(format!("duplicate active request id {rid}"));
                }
                if self.active.len() >= MAX_ACTIVE_REQUESTS {
                    return Err(format!(
                        "too many active requests (> {MAX_ACTIVE_REQUESTS})"
                    ));
                }
                if validate_path_bytes(&request.path_bytes).is_none() {
                    let info = StreamDataInfo::error(Status::InvalidRequest)
                        .map_err(|_| "failed to encode StreamData error".to_owned())?;
                    self.send_frame(FrameType::StreamData, rid, 0, &info.encode())?;
                    return Ok(false);
                }
                self.prune_stream_handles();
                let flow = Arc::new(StreamFlow::new());
                let cancel = Arc::new(AtomicBool::new(false));
                let job = StreamJob {
                    rid,
                    request,
                    flow: Arc::clone(&flow),
                    tx: self.tx.clone(),
                };
                self.streams.insert(
                    rid,
                    StreamRuntime {
                        flow: Arc::clone(&flow),
                        next_seq: 0,
                    },
                );
                self.active.insert(
                    rid,
                    ActiveRequest {
                        cancel,
                        phase: Phase::Pending,
                    },
                );
                match thread::Builder::new()
                    .name(format!("lfl-stream-{rid}"))
                    .spawn(move || stream_worker_loop(job))
                {
                    Ok(handle) => {
                        self.stream_handles.push(handle);
                    }
                    Err(_) => {
                        self.streams.remove(&rid);
                        self.active.remove(&rid);
                        let info = StreamDataInfo::error(Status::Busy)
                            .map_err(|_| "failed to encode StreamData error".to_owned())?;
                        self.send_frame(FrameType::StreamData, rid, 0, &info.encode())?;
                    }
                }
                Ok(false)
            }
            ClientMessage::StreamCredit(bytes) => {
                if let Some(stream) = self.streams.get(&rid) {
                    stream
                        .flow
                        .add_credit(bytes)
                        .map_err(|message| format!("stream {rid}: {message}"))?;
                }
                Ok(false)
            }
            ClientMessage::ListDirRequest(request) => {
                if self.active.contains_key(&rid) {
                    return Err(format!("duplicate active request id {rid}"));
                }
                if self.active.len() >= MAX_ACTIVE_REQUESTS {
                    return Err(format!(
                        "too many active requests (> {MAX_ACTIVE_REQUESTS})"
                    ));
                }
                self.prune_list_handles();
                let cancel = Arc::new(AtomicBool::new(false));
                self.lists.insert(rid, 0);
                self.active.insert(
                    rid,
                    ActiveRequest {
                        cancel: Arc::clone(&cancel),
                        phase: Phase::Pending,
                    },
                );
                let job = ListDirJob {
                    rid,
                    request,
                    cancel,
                    tx: self.tx.clone(),
                };
                match thread::Builder::new()
                    .name(format!("lfl-list-{rid}"))
                    .spawn(move || list_dir_worker_loop(job))
                {
                    Ok(handle) => self.list_handles.push(handle),
                    Err(_) => self.finish_list(rid, Some(Status::Busy))?,
                }
                Ok(false)
            }
            ClientMessage::Cancel => {
                if self.lists.contains_key(&rid) {
                    if let Some(state) = self.active.get(&rid) {
                        state.cancel.store(true, Ordering::SeqCst);
                    }
                    self.lists.remove(&rid);
                    self.active.remove(&rid);
                    self.list_outputs.retain(|queued| queued.rid != rid);
                    return Ok(false);
                }
                if let Some(stream) = self.streams.remove(&rid) {
                    stream.flow.cancel();
                    self.active.remove(&rid);
                    return Ok(false);
                }
                if let Some(state) = self.active.get(&rid) {
                    state.cancel.store(true, Ordering::SeqCst);
                    if self.prepared.remove(&rid).is_some() {
                        self.ready_order.retain(|(queued, _)| *queued != rid);
                        self.active.remove(&rid);
                    } else if self.pool.cancel_queued(rid)
                        || self.preview_pool.cancel_queued(rid)
                        || self.probe_pool.cancel_queued(rid)
                    {
                        self.active.remove(&rid);
                    }
                    // A running job keeps its active entry until WorkerDone;
                    // the cancellation flag suppresses its result.
                }
                Ok(false)
            }
            ClientMessage::CacheQuery => {
                if self.active.contains_key(&rid) {
                    return Err(format!(
                        "CacheQuery request id {rid} is an active thumbnail request"
                    ));
                }
                let Some(cache) = self.cache.as_ref() else {
                    return Err("missing cache after handshake".into());
                };
                let stats = cache.stats();
                self.send_frame(FrameType::CacheStats, rid, 0, &stats.encode())?;
                Ok(false)
            }
            ClientMessage::CacheClear => {
                if self.active.contains_key(&rid) {
                    return Err(format!(
                        "CacheClear request id {rid} is an active thumbnail request"
                    ));
                }
                let Some(cache) = self.cache.as_ref() else {
                    return Err("missing cache after handshake".into());
                };
                let (bytes, entries) = cache.clear();
                let payload = crate::protocol::encode_cache_cleared(bytes, entries);
                self.send_frame(FrameType::CacheCleared, rid, 0, &payload)?;
                Ok(false)
            }
            ClientMessage::Ping(nonce) => {
                self.send_frame(FrameType::Pong, 0, 0, &nonce)?;
                Ok(false)
            }
            ClientMessage::VideoProbeRequest(request) => {
                let Some(hello) = self.hello.as_ref().map(Arc::clone) else {
                    return Err("missing handshake".into());
                };
                if self.active.contains_key(&rid) {
                    return Err(format!("duplicate active request id {rid}"));
                }
                if self.active.len() >= MAX_ACTIVE_REQUESTS {
                    return Err(format!(
                        "too many active requests (> {MAX_ACTIVE_REQUESTS})"
                    ));
                }
                if validate_path_bytes(&request.path_bytes).is_none() {
                    self.enqueue_video_error(rid, Status::InvalidRequest)?;
                    return Ok(false);
                }
                self.prune_video_handles();
                let cancel = Arc::new(AtomicBool::new(false));
                let job = VideoProbeJob {
                    rid,
                    request,
                    cancel: Arc::clone(&cancel),
                    timeout_ms: hello.request_timeout_ms.max(5000),
                };
                let tx = self.tx.clone();
                match thread::Builder::new()
                    .name(format!("lfl-video-{rid}"))
                    .spawn(move || video_probe_worker_loop(job, tx))
                {
                    Ok(handle) => {
                        self.active.insert(
                            rid,
                            ActiveRequest {
                                cancel,
                                phase: Phase::Pending,
                            },
                        );
                        self.video_handles.push(handle);
                    }
                    Err(_) => self.enqueue_video_error(rid, Status::Busy)?,
                }
                Ok(false)
            }
            ClientMessage::Shutdown => Ok(true),
        }
    }

    fn prune_stream_handles(&mut self) {
        let mut still_running = Vec::new();
        for handle in self.stream_handles.drain(..) {
            if handle.is_finished() {
                let _ = handle.join();
            } else {
                still_running.push(handle);
            }
        }
        self.stream_handles = still_running;
    }

    fn prune_list_handles(&mut self) {
        let mut still_running = Vec::new();
        for handle in self.list_handles.drain(..) {
            if handle.is_finished() {
                let _ = handle.join();
            } else {
                still_running.push(handle);
            }
        }
        self.list_handles = still_running;
    }

    fn prune_video_handles(&mut self) {
        let mut still_running = Vec::new();
        for handle in self.video_handles.drain(..) {
            if handle.is_finished() {
                let _ = handle.join();
            } else {
                still_running.push(handle);
            }
        }
        self.video_handles = still_running;
    }

    fn list_cancelled(&self, rid: u32, cancel: &Arc<AtomicBool>) -> bool {
        cancel.load(Ordering::SeqCst)
            || !self.lists.contains_key(&rid)
            || self
                .active
                .get(&rid)
                .is_none_or(|state| state.cancel.load(Ordering::SeqCst))
    }

    fn on_list_batch(
        &mut self,
        rid: u32,
        cancel: Arc<AtomicBool>,
        payload: Vec<u8>,
    ) -> Result<(), String> {
        if self.list_cancelled(rid, &cancel) {
            return Ok(());
        }
        self.list_outputs.push_back(ListOutFrame {
            rid,
            payload,
            final_frame: false,
        });
        self.flush_outputs()
    }

    fn on_list_done(&mut self, rid: u32, cancel: Arc<AtomicBool>) -> Result<(), String> {
        if self.list_cancelled(rid, &cancel) {
            return Ok(());
        }
        self.finish_list(rid, None)
    }

    fn on_list_error(
        &mut self,
        rid: u32,
        cancel: Arc<AtomicBool>,
        status: Status,
    ) -> Result<(), String> {
        if self.list_cancelled(rid, &cancel) {
            return Ok(());
        }
        self.finish_list(rid, Some(status))
    }

    fn finish_list(&mut self, rid: u32, error: Option<Status>) -> Result<(), String> {
        if !self.lists.contains_key(&rid) {
            return Ok(());
        }
        let info = match error {
            Some(status) => ListDirDataInfo {
                status,
                flags: 0,
                entry_count: 0,
                data_len: 0,
            },
            None => ListDirDataInfo {
                status: Status::Ok,
                flags: LIST_DIR_FLAG_FINAL,
                entry_count: 0,
                data_len: 0,
            },
        };
        self.list_outputs.push_back(ListOutFrame {
            rid,
            payload: info.encode().to_vec(),
            final_frame: true,
        });
        self.flush_outputs()
    }

    fn on_video_probe_done(
        &mut self,
        rid: u32,
        cancel: Arc<AtomicBool>,
        outcome: Result<VideoProbeDataInfo, Status>,
    ) -> Result<(), String> {
        let Some(state) = self.active.get(&rid) else {
            return Ok(());
        };
        if state.cancel.load(Ordering::SeqCst)
            || cancel.load(Ordering::SeqCst)
            || matches!(outcome, Err(Status::Canceled))
        {
            self.active.remove(&rid);
            return Ok(());
        }
        let prepared = match outcome {
            Ok(info) => PreparedResult::video(info),
            Err(status) => PreparedResult::video_error(status),
        };
        if let Some(state) = self.active.get_mut(&rid) {
            state.phase = Phase::Sending;
        }
        self.prepared.insert(rid, prepared);
        self.ready_order.push((rid, 0));
        self.flush_outputs()
    }

    fn on_stream_frame(
        &mut self,
        rid: u32,
        flow: Arc<StreamFlow>,
        reserved: u64,
        payload: Vec<u8>,
        final_frame: bool,
    ) -> Result<(), String> {
        let Some(stream) = self.streams.get_mut(&rid) else {
            flow.complete(reserved, reserved.saturating_sub(payload.len() as u64));
            return Ok(());
        };
        let seq = stream.next_seq;
        stream.next_seq = stream.next_seq.wrapping_add(1);
        let payload_len = payload.len() as u64;
        if let Err(err) = self.send_frame(FrameType::StreamData, rid, seq, &payload) {
            flow.complete(reserved, 0);
            return Err(err);
        }
        flow.complete(reserved, reserved.saturating_sub(payload_len));
        if final_frame {
            self.streams.remove(&rid);
            self.active.remove(&rid);
        }
        Ok(())
    }

    fn on_worker_done(
        &mut self,
        rid: u32,
        cancel: Arc<AtomicBool>,
        outcome: Outcome,
    ) -> Result<(), String> {
        let Some(state) = self.active.get(&rid) else {
            return Ok(());
        };
        if state.cancel.load(Ordering::SeqCst)
            || cancel.load(Ordering::SeqCst)
            || matches!(outcome, Outcome::Error(Status::Canceled))
        {
            self.active.remove(&rid);
            return Ok(());
        }
        let prepared = match outcome {
            Outcome::Thumb(thumb, hit) => PreparedResult::success(thumb, hit),
            Outcome::Error(status) => PreparedResult::error(status),
        };
        if let Some(state) = self.active.get_mut(&rid) {
            state.phase = Phase::Sending;
        }
        self.prepared.insert(rid, prepared);
        self.ready_order.push((rid, 0));
        self.flush_outputs()
    }

    fn on_preview_done(
        &mut self,
        rid: u32,
        cancel: Arc<AtomicBool>,
        outcome: PreviewOutcome,
    ) -> Result<(), String> {
        let Some(state) = self.active.get(&rid) else {
            return Ok(());
        };
        if state.cancel.load(Ordering::SeqCst)
            || cancel.load(Ordering::SeqCst)
            || matches!(outcome, PreviewOutcome::Error(Status::Canceled))
        {
            self.active.remove(&rid);
            return Ok(());
        }
        let prepared = match outcome {
            PreviewOutcome::Image(image) => PreparedResult::preview(image),
            PreviewOutcome::Error(status) => PreparedResult::preview_error(status),
        };
        if let Some(state) = self.active.get_mut(&rid) {
            state.phase = Phase::Sending;
        }
        self.prepared.insert(rid, prepared);
        self.ready_order.push((rid, 1));
        self.flush_outputs()
    }

    fn on_probe_done(
        &mut self,
        rid: u32,
        cancel: Arc<AtomicBool>,
        outcome: Result<ProbeOutcome, Status>,
    ) -> Result<(), String> {
        let Some(state) = self.active.get(&rid) else {
            return Ok(());
        };
        if state.cancel.load(Ordering::SeqCst)
            || cancel.load(Ordering::SeqCst)
            || matches!(outcome, Err(Status::Canceled))
        {
            self.active.remove(&rid);
            return Ok(());
        }
        let prepared = match outcome {
            Ok(outcome) => PreparedResult::probe(outcome),
            Err(status) => PreparedResult::probe_error(status),
        };
        if let Some(state) = self.active.get_mut(&rid) {
            state.phase = Phase::Sending;
        }
        self.prepared.insert(rid, prepared);
        self.ready_order.push((rid, 0));
        self.flush_outputs()
    }

    fn cancel_all_and_shutdown(self) {
        for state in self.active.values() {
            state.cancel.store(true, Ordering::SeqCst);
        }
        for stream in self.streams.values() {
            stream.flow.cancel();
        }
        self.pool.shutdown();
        self.preview_pool.shutdown();
        self.probe_pool.shutdown();
        wait_handles_bounded(self.stream_handles);
        wait_handles_bounded(self.list_handles);
        wait_handles_bounded(self.video_handles);
    }
}

/// Run the stdio protocol over arbitrary reader/writer streams and return the
/// process exit code (0 clean EOF/Shutdown, non-zero fatal protocol/IO error).
pub fn run<R: Read + Send + 'static, W: Write>(
    mut reader: R,
    writer: W,
    config: EngineConfig,
) -> i32 {
    let (tx, rx) = mpsc::channel::<Event>();
    let reader_tx = tx.clone();
    let _reader_handle =
        match thread::Builder::new()
            .name("lfl-thumb-stdin".into())
            .spawn(move || loop {
                match crate::protocol::read_frame(&mut reader) {
                    Ok(Some(frame)) => {
                        if reader_tx.send(Event::Frame(frame)).is_err() {
                            break;
                        }
                    }
                    Ok(None) => {
                        let _ = reader_tx.send(Event::Eof);
                        break;
                    }
                    Err(err) => {
                        let _ = reader_tx.send(Event::InputError(err.to_string()));
                        break;
                    }
                }
            }) {
            Ok(handle) => handle,
            Err(err) => {
                diag!("lfl-thumb-helper: fatal: failed to spawn stdin reader: {err}");
                return 3;
            }
        };

    let mut conn =
        match Connection::new(writer, config.binary_sha256, config.cache_base_override, tx) {
            Ok(conn) => conn,
            Err(message) => {
                diag!("lfl-thumb-helper: fatal: {message}");
                return 3;
            }
        };
    let mut exit_code = 0i32;
    loop {
        let event = match rx.recv_timeout(RECV_TICK) {
            Ok(event) => event,
            Err(mpsc::RecvTimeoutError::Timeout) => {
                if let Some(cache) = conn.cache.as_ref() {
                    cache.maintenance_tick();
                }
                continue;
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => break,
        };
        match event {
            Event::Frame(frame) => {
                let rid = frame.request_id;
                match decode_client_frame(frame) {
                    Ok(message) => match conn.handle_message(rid, message) {
                        Ok(true) => break,
                        Ok(false) => {
                            if let Some(cache) = conn.cache.as_ref() {
                                cache.maintenance_tick();
                            }
                        }
                        Err(message) => {
                            diag!("lfl-thumb-helper: protocol error: {message}");
                            conn.send_error_frame_best_effort(&message);
                            exit_code = 2;
                            break;
                        }
                    },
                    Err(err) => {
                        let message = err.to_string();
                        diag!("lfl-thumb-helper: protocol error: {message}");
                        conn.send_error_frame_best_effort(&message);
                        exit_code = 2;
                        break;
                    }
                }
            }
            Event::WorkerDone {
                rid,
                cancel,
                outcome,
            } => {
                if let Err(message) = conn.on_worker_done(rid, cancel, outcome) {
                    diag!("lfl-thumb-helper: fatal: {message}");
                    exit_code = 3;
                    break;
                }
            }
            Event::PreviewDone {
                rid,
                cancel,
                outcome,
            } => {
                if let Err(message) = conn.on_preview_done(rid, cancel, outcome) {
                    diag!("lfl-thumb-helper: fatal: {message}");
                    exit_code = 3;
                    break;
                }
            }
            Event::ProbeDone {
                rid,
                cancel,
                outcome,
            } => {
                if let Err(message) = conn.on_probe_done(rid, cancel, outcome) {
                    diag!("lfl-thumb-helper: fatal: {message}");
                    exit_code = 3;
                    break;
                }
            }
            Event::StreamFrame {
                rid,
                flow,
                reserved,
                payload,
                final_frame,
            } => {
                if let Err(message) =
                    conn.on_stream_frame(rid, flow, reserved, payload, final_frame)
                {
                    diag!("lfl-thumb-helper: fatal: {message}");
                    exit_code = 3;
                    break;
                }
            }
            Event::ListBatch {
                rid,
                cancel,
                payload,
            } => {
                if let Err(message) = conn.on_list_batch(rid, cancel, payload) {
                    diag!("lfl-thumb-helper: fatal: {message}");
                    exit_code = 3;
                    break;
                }
            }
            Event::ListDone { rid, cancel } => {
                if let Err(message) = conn.on_list_done(rid, cancel) {
                    diag!("lfl-thumb-helper: fatal: {message}");
                    exit_code = 3;
                    break;
                }
            }
            Event::ListError {
                rid,
                cancel,
                status,
            } => {
                if let Err(message) = conn.on_list_error(rid, cancel, status) {
                    diag!("lfl-thumb-helper: fatal: {message}");
                    exit_code = 3;
                    break;
                }
            }
            Event::VideoProbeDone {
                rid,
                cancel,
                outcome,
            } => {
                if let Err(message) = conn.on_video_probe_done(rid, cancel, outcome) {
                    diag!("lfl-thumb-helper: fatal: {message}");
                    exit_code = 3;
                    break;
                }
            }
            Event::Eof => break,
            Event::InputError(message) => {
                diag!("lfl-thumb-helper: protocol error: {message}");
                conn.send_error_frame_best_effort(&message);
                exit_code = 2;
                break;
            }
        }
    }
    conn.cancel_all_and_shutdown();
    exit_code
}

#[cfg(test)]
mod tests {
    use super::thumb_worker_limit_for_cpus;

    #[test]
    fn thumb_worker_limit_scales_with_cpus() {
        assert_eq!(thumb_worker_limit_for_cpus(0), 1);
        assert_eq!(thumb_worker_limit_for_cpus(1), 1);
        assert_eq!(thumb_worker_limit_for_cpus(2), 1);
        assert_eq!(thumb_worker_limit_for_cpus(3), 2);
        assert_eq!(thumb_worker_limit_for_cpus(4), 2);
        assert_eq!(thumb_worker_limit_for_cpus(16), 2);
    }
}

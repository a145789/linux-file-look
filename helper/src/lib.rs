//! Shared implementation for the `lfl-thumb-helper` binary.

pub mod cache;
pub mod codec;
pub mod engine;
pub mod image;
pub mod probe;
pub mod protocol;
pub mod source;
pub mod video_probe;

/// Helper release version reported in `HelloAck` and the embedded manifest.
pub const HELPER_VERSION: &str = "1.0.0";

/// Fixed build identifier compiled into `HelloAck` and the embedded manifest.
pub const BUILD_ID: &str = "lfl-thumb-1.0.0-r7";

# Changelog

All notable changes to **Linux File Look** will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.2.0] - 2026-12-25

### Added

- **缩略图画质预设**：在设置界面为可选 Rust helper 新增低 / 中 / 高三档缩略图画质预设。
- **原生 OLE 虚拟拖出与 `Ctrl+C` 复制文件**：支持未缓存文件通过 Windows 原生 OLE 虚拟文件流式拖出（无临时文件、零延迟启动拖拽），新增 `Ctrl+C` / 右键“复制文件”暂存到剪贴板及状态栏可拖出卡片。

### Changed

- **升级 MyGo 至 `v1.0.0-beta.16`**：同步更新工具链锁定版本与构建配置。

### Performance

- **Windows 内存与帧率优化**：优化大图预览降采样与 EXIF 方向处理（`RGBA`/`NRGBA` 快速路径）、缩略图按 key 细粒度通知与 O(1) 可见行引用追踪、列表滚动分配与拖放悬停校验缓存、异步日志写入及低开销 `GOGC`/内存回收。
- **Rust helper 性能与内存优化**：优化 helper 解码、缓存与协议处理路径，降低内存占用与 CPU 开销。

### Fixed

- **多选与拖出交互修复**：修复列表/大图标多选框选与拖出拖拽手势冲突。

## [0.1.0] - 2026-12-25

### Added

- **只读 SSH/SFTP 文件浏览**：支持密码与 OpenSSH 私钥认证、严格 `known_hosts` 主机指纹首次确认（拒绝密钥变更与吊销）、Windows 凭据管理器存储秘密、默认连接启动自动连接。
- **双视图与多标签/多窗口**：列表（Details）与虚拟化大图标（GridView）视图切换、多同级窗口与标签页拖拽重排/拖出独立窗、Quick Access 快速访问目录固定。
- **独立只读预览窗口**：支持文本与常见编程语言/配置文件语法高亮、Markdown 排版预览与源码切换、JPG/PNG/GIF/WebP/BMP 图片（含 EXIF 方向校正与降采样）、本地回环 Range 流式视频播放。
- **文件传输与拖拽**：单文件下载（`.part` 原子改名）、列表滑动框选、拖出复制到资源管理器/桌面、拖入文件/文件夹上传（冲突确认与取消安全清理）。
- **交互式远程 Shell**：在目录或空白处右键复用当前 SSH 连接打开 PTY 终端窗口（`libghostty-vt`）。
- **可选 Rust 缩略图与只读加速 helper**（默认关闭，按连接显式同意启用）：支持 `x86_64/aarch64-unknown-linux-musl` 静态内嵌、远端私有缓存、大图预览降采样、文本/`.ts` 预检、信用流控 `StreamRead` 与 SHA-256 校验、流式目录列举与视频容器头探测/尾部 `moov` 预热。
- **签名与静默自动更新**：基于 Ed25519 签名的 GitHub Releases 更新机制，支持增量 delta 更新、启动后与定期后台自动检查、后台静默下载安装（下次启动生效或一键重启）、异常启动自动回滚及设置界面管理。
- **发布与 CI 基础设施**：提供 Windows 安装包（NSIS）、便携版 ZIP、PowerShell 一键安装脚本（`install.ps1`）、`SHA256SUMS` 校验清单以及 GitHub Actions 自动化构建与发版流程。

[Unreleased]: https://github.com/a145789/linux-file-look/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/a145789/linux-file-look/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/a145789/linux-file-look/releases/tag/v0.1.0

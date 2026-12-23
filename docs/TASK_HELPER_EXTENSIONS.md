# 任务：Rust Helper 扩展能力（预览加速、流式读取、目录/预检卸载与视频探针）

状态：四个阶段均已实现并独立提交；协议见 `docs/THUMBNAIL_HELPER_PROTOCOL.md`，本机实测与实机验收边界见 `docs/HELPER_EXTENSIONS_PERFORMANCE.md`。执行前先读 `AGENTS.md` 与协议文档。

本任务在现有可选 Rust helper（伴随 SSH 连接 + `LFLH` 二进制帧协议 + 信用流控）基础上，分阶段扩展四组**纯只读**能力，用于提升双机传输稳定性、界面展示稳定性，并降低客户端内存与性能占用。默认未启用或不可用时，所有路径必须无缝回退到现有纯 SFTP 行为。建议按 Phase 1 → 4 逐阶段落地并独立验收，不要一次性铺开。

## 核心原则与协议演进

- **严格保持用户目录只读**：扩展后 helper 仍只能以只读方式访问用户文件与目录，唯一远端写入仍是既有私有会话安装与私有缩略图缓存目录。
- **能力协商与回退**：沿用 `LFLH` 20 字节固定帧头与 **65536 B** 单帧硬上限；通过协议版本升级（v2）或 `HelloAck.capabilities` 能力位图按功能启用新帧类型。旧版 helper、未启用、启动失败、超时或协议异常时只关闭伴随会话并回退纯 SFTP，不影响主浏览连接。
- **重新同意与文案**：每次变更 helper 行为并递增 `build_id` 时，必须沿用既有机制要求用户重新显式同意；同步更新设置页的同意说明文案，明确 helper 除生成图片缩略图外，还会用于只读的大图预览降采样、文本预检、流式读取及目录 / 媒体头探测加速。
- **安全与路径硬红线**：
  - 所有路径必须为规范绝对 POSIX 路径（无 NUL、空段、`.`、`..`、尾斜杠）。
  - 普通文件只读打开：`O_NOFOLLOW|O_CLOEXEC|O_NONBLOCK|O_NOCTTY`，`fstat` 复核 `S_IFREG`，读取前后校验 `dev/ino/size/mtime_ns/ctime_ns` 与路径 `lstat` 身份，变化返回 `source_changed`。
  - 目录只读打开：`O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC`，禁止跟随符号链接。
  - 所有新请求必须携带非零 `request_id` 并支持 `Cancel(request_id)` 及时中止、释放 fd 与缓冲。
- **内存与并发契约**：
  - 严格信用流控与有界缓冲，绝不将大文件或完整大目录一次性读入 helper 内存。
  - Go 侧保持 `App.previewSlots = 2`、gate/epoch 两阶段作废（先失效再 cancel）、裸 `io.EOF` 语义（包装 EOF 原样传播）与主线程 UI 信号规则。
- **防饥饿与流量隔离**：重流量推流（Phase 3）不得阻塞 `Ping` 或饿死高优先级交互请求（缩略图、文本预检、列目录、视频头探针）。实现 Phase 3 时必须在调度器内做帧级优先级（交互请求优先于大流），或为大流使用独立伴随 SSH channel（仍复用已钉定主机公钥的认证）。
- **零外部运行时依赖**：保持 Rust `1.98.1` + `Cargo.lock` + 离线 vendor + `x86_64/aarch64-unknown-linux-musl` 静态构建；若引入压缩/哈希 crate，须为纯 Rust、离线 vendor 完整且不引入 C 工具链依赖。

## 分阶段范围与设计

### Phase 1：大图预览远端降采样（`ImagePreview`）

- **目标**：消除查看窗打开大图时的整图传输（最高 64 MiB）与 Windows Go 堆瞬时峰值（1 亿像素 RGBA 解码 ~381 MiB + 缩小 RGBA ~64 MiB），同时加速高延迟链路下的开图体验。
- **协议与行为**：
  - 新增预览请求 / 响应帧（`ImagePreviewRequest` / `ImagePreviewData`），携带规范路径、列表 `size/mtime_secs` 与期望最大边 `max_side`（上限 **4096**，保持现有显示缩放边界）。
  - 复用 helper 现有安全解码、PNG 辅助块忽略、GIF 首帧预检、JPEG APP1 EXIF 方向（1..8）与缩小管线，但预算放宽至与手动预览一致（源 ≤64 MiB、单边 ≤16384 px、总像素 ≤1 亿，单张超时如 10–15 s，可随时 `Cancel`）。
  - 透明源输出 RGBA PNG 保留 alpha，不透明源输出高质量 JPEG；响应必须带回校正方向后的**原始宽高**（`orig_width / orig_height`）供查看窗标题栏展示。
  - **不写入** 256 MiB 服务端缩略图持久缓存（避免大图预览把列表缩略图大量淘汰）；仅在本次请求生命周期内处理并释放。
  - 输出允许分片通过信用流控回传；客户端在后台 `ui.NewBitmap`，`PreviewModel.ImageWidth/Height` 仍记录原始尺寸。
- **回退**：helper 未启用/不支持该能力位、伴随会话失败或返回可降级错误时，按错误类型提示或无缝回退现有纯 SFTP 预览路径（源损坏 / 超限仍直接提示错误并提供下载入口，不重复拉原图重试）。

### Phase 2：文本 / `.ts` 远端预检与首段读取（`ProbeRead`）

- **目标**：消除批量预览和 `.ts` 歧义判别时的多次 SFTP 往返与无用二进制正文读取，显著加快文本 / 代码 / Markdown 打开速度。
- **协议与行为**：
  - 单次 `ProbeReadRequest` 在远端完成：`O_NOFOLLOW` 只读打开 → 读取前 8 KiB 做二进制嗅探（严格沿用现有 NUL 与非法 UTF-8 字节比例 >10% 规则）。
  - 判为二进制时立即返回 `is_binary=1` 与真实 `file_size`（**零正文传输**）。
  - 判为文本时继续读满至多 **256 KiB**，返回 `file_size`、`bytes_read`（UTF-8 校验前原始字节数）、`truncated`（仅当 `file_size > 256 KiB` 且实际读满 256 KiB 时为真）与可选轻量压缩正文（LZ4 或 Zstd，带明确未压缩上限防炸弹）。
  - Go 侧无缝接入现有 `previewProbe` 并发合并与 `.ts` 转视频逻辑；空文件、读取错误及重试语义与现有规则完全一致。

### Phase 3：信用流控流式读通道（`StreamRead`，分流下载 / 拖出暂存 / 视频 Range）

- **目标**：突破 `pkg/sftp` 单文件 32 KiB × 64 并发（每 RTT 上限 2 MiB）的广域网吞吐瓶颈；将下载、拖出暂存、视频流与目录浏览物理隔离，消除队头阻塞；为下载 / 拖出补齐端到端内容完整性校验。
- **协议与行为**：
  - `StreamReadRequest(path, offset, length, flags)` 发起连续读取，helper 顺序读盘并按信用流控持续推流，不受逐包 RTT 限制；数据帧仍遵守 65536 B 单帧上限。
  - 允许在能力协商中为流式读启用更大的信用窗口（如 4–8 MiB，按内存预算封顶），单路 helper 内部读缓冲保持有界（≤256–512 KiB）。
  - **自适应按块压缩**：顺序整文件流（下载 / 拖出）可对首块试探轻量压缩（LZ4 / Zstd）；若压缩收益 <10%（如 mp4/jpg/zip），该流后续块自动退回零开销原样透传。视频 Range 流默认不压缩，避免额外 CPU 开销。
  - **零额外读盘的完整性校验**：顺序读取结束时尾帧附带流式 BLAKE3 或 SHA-256 摘要；客户端写 `.part` 时同步计算并校验，不符则视为失败且不破坏已有目标文件。
  - **故障隔离与降级**：伴随连接在流中途断开或报错时，不得影响主 SFTP 会话；下载 / 拖出必须保留已确认字节边界，可按明确错误中止清理 `.part`，或按偏移无缝降级回纯 SFTP 续拉剩余区间（严禁把不完整数据当成完成文件改名）。

### Phase 4：大目录可取消流式列举（`ListDir`）与轻量视频容器头探针（`VideoProbe`）

#### 4A：`ListDir`（大目录可取消流式列举）

- **目标**：降低万级文件目录的报文体积与客户端解析分配；消除取消目录切换时 `pkg/sftp` `ReadDirContext` worker 必须跑完的拖尾内存与带宽占用。
- **设计**：
  - helper 以 `O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC` 打开目录，按批（如 256–512 项/批）通过紧凑二进制编码流式回传（可选轻量压缩），包含名称、类型、大小、mtime 等列表必需字段。
  - 异常名过滤规则与 `sftpfs.List` 保持对齐；可选在远端做廉价本地 `stat` 标注符号链接目标是否为目录（失败保留 symlink 原样）。
  - 收到 `Cancel` 时立即停止 `readdir` 循环并关闭目录 fd，零拖尾。
  - 未启用 / 失败时无缝退回 `sftpfs.List`；客户端 `FilterHidden` / `SortEntries` / 选区所有权规则不变。

#### 4B：`VideoProbe`（轻量视频容器头探针）

- **目标**：在不引入 ffmpeg 的前提下，提前识别封装格式与音视频编码兼容性，减少不支持格式的黑屏等待，并优化尾部 `moov` MP4 的起播延迟。
- **设计**：
  - 纯 Rust 轻量解析 MP4/M4V/MOV 与 MKV/WebM 容器头（不解码视频帧、不引入重型外部库、严格限制读头/尾字节数防恶意文件）。
  - 返回容器类型、主要视频 / 音频编码标签（如 H.264、HEVC、VP9、AV1、AAC、Opus）及是否存在兼容性风险；UI 可在播放器报错前提前给出明确提示（如“该视频编码可能无法在内置播放器播放，建议下载观看”）。
  - 若 MP4 的 `moov` atom 位于文件尾部且体积较小（如 ≤2 MiB），探针可返回其偏移与长度，并可选随探针预取供 `internal/stream` 在本地预热，减少弱网起播的反复 Range Seek。

## 明确不做（红线）

- **不开放用户目录写权限**：本任务不含拖入上传加速（如小文件打包流式上传）。若未来需要，必须另立专题进行独立安全模型评审与用户授权设计。
- **不做通用 RPC / 远程命令执行**：严禁增加任意命令、脚本、监听端口或常驻 daemon/systemd/cron。
- **不引入重型外部依赖**：严禁引入 ffmpeg、ImageMagick、libvips、poppler 等外部二进制或子进程。
- **不放宽既有安全与工程边界**：默认关闭、拒 `root`、严格主机密钥钉定、严禁 `InsecureIgnoreHostKey`、不升级锁定依赖（MyGo `v1.0.0-beta.15`）、不放宽 `tools/testsftp` 的只读与拒绝 exec 约束。

## 验收与交付

- **Rust**：为各阶段新增单测与集成测试（路径校验、`source_changed`、超时 / `Cancel` 及时中止、大文件流式有界内存、压缩比回退与防炸弹上限、损坏文件、容器头解析边界）；通过 `pwsh ./helper/test.ps1` 与离线双架构 musl 构建（如新增纯 Rust crate，必须完整 vendor 进 `helper/vendor/` 并更新 `Cargo.lock`）。
- **Go**：用 fake provider 与独立回环 SSH/helper 夹具覆盖能力位协商、关闭 / 故障无缝回退纯 SFTP、预览降采样与原始尺寸保留、`.ts` 与批量预检、流式读写校验与断线隔离、万级目录列举取消、视频探针提示及 `moov` 预热。
- **性能与内存记录**（按实现阶段记录，不要改写既有历史报告）：
  - Phase 1：大图（≥4000 px / ≥16 MiB）预览传输字节、首帧耗时与 Go 堆峰值对比。
  - Phase 2：批量文本 + 二进制混合预检往返次数与总耗时对比。
  - Phase 3：100 / 200 ms RTT 下流式读吞吐、压缩数据收益、主浏览切目录响应延迟及 helper 峰值内存。
  - Phase 4：万级目录首屏与取消拖尾对比、尾部 `moov` MP4 起播往返次数。
- **必过命令**：
  - `go test -count=1 ./... -timeout 240s`
  - `go vet ./...`
  - `go tool mygo vet ./...`
  - `go build ./...`
  - `pwsh ./helper/test.ps1`
  - `pwsh ./build.ps1 -SkipInstaller`
- **环境边界诚实说明**：若在无 C 编译器或无 Linux 的 Windows 本机执行，须明确标注未本地跑 `-race` 与 Linux 实机集成测试（依赖 `.github/workflows/ci.yml` Ubuntu job 与后续实机验收覆盖）。
- **文档同步**：每完成一个阶段，同步更新 `docs/THUMBNAIL_HELPER_PROTOCOL.md`（协议与能力位）、`AGENTS.md`（新增硬性不变量 / 边界）与 `README.md`（面向用户的简洁说明）。

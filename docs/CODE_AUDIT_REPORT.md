# Linux File Look 项目全面工程与代码审核报告

- **审核日期**：2026-12-22
- **代码基线**：`HEAD 1f5ddd3`（共 38 次提交）
- **审核范围**：全仓生产代码（`main.go`、`internal/remote`、`internal/remote/sftpfs`、`internal/stream`、`internal/thumbhelper`、`internal/config`、`internal/preview`、`internal/app`、`internal/ui`、`helper/src`）、构建与工具脚本（`build.ps1`、`helper/build.ps1`、`helper/scripts/rust-env.ps1`、`mygo.json`、`go.mod`、`helper/Cargo.toml`）及协议/规范文档。
- **审核维度**：潜在 Bug 与并发竞态、安全与不变量合规、跨平台/Linux 实机兼容性、性能与内存边界、代码质量与工程体系。

---

## 1. 执行摘要与总体结论

### 1.1 总体评价

本项目整体工程水准显著高于常规桌面小工具：

- **架构边界清晰**：核心包（`remote`、`sftpfs`、`preview`、`stream`、`config`、`thumbhelper`）严格保持单向依赖、零 UI 耦合；主 SFTP 浏览层与拖入上传写路径、可选 Rust 缩略图 helper 伴随连接之间的安全隔离设计扎实。
- **防御意识强**：主机密钥严格校验、系统凭据托管、预览 2 槽并发与 `previewGate` / `previewEpoch` 两阶段作废、取消隔离不关闭共享会话、`http.ServeContent` 与有界预读、MyGo `ui.Tester` 组件像素/交互测试均达到高工程标准。
- **实测基线健康**：`go vet ./...` 与 `go tool mygo vet ./...` 均零告警，8 个 Go 包单元测试全部通过，平均语句覆盖率约 **85.8%**。

然而，在近期高频叠加多窗口、拖拽上传/拖出、可选 Rust 缩略图 helper、大图标视图和设置面板后，全仓暴露出两类系统性风险盲区：

1. **Linux 实机测试、解码安全边界与 `-race` 检查长期空白**：全仓无 CI 流水线；Rust helper 仅在 Windows 上跑 `#[cfg(not(unix))]` 分支，导致 Linux 专属 `#[cfg(unix)]` 目录遍历代码存在 **P0 级实机必现缺陷**（服务端缓存统计归零、LRU 淘汰与「清空缓存」100% 失效）；同时 `helper/src/image.rs` 未对第三方解码器设置内存上限，一个 ~60 字节的畸形 WebP `EXIF` chunk 即可触发 **~4 GiB 无界分配 OOM / `abort`（P0）**；因本机无 C 编译器未跑 `-race`，Go 侧亦潜伏真实 **Data Race** 与 **`WaitGroup` 并发 `Add/Wait` Panic**。
2. **跨层契约漂移与近期新特性集成缺口**：`config.json` 缩略图配置在启动时被无条件清零、左侧栏“已保存的连接”点击 100% 失效、批处理语法高亮分词器漏发普通文本 token 导致大面积错色、工具栏声明的 4 个导航快捷键从未注册、覆盖上传先 `Remove` 后 `Rename` 破坏原子替换、编辑连接修改主机时错误复用旧主机密码与 helper 授权、拖出缓存未按连接隔离导致跨主机文件内容串号。

### 1.2 问题分级汇总

所有条目均经逐行核对源码并排除误报（例如核实 MyGo `ui/flow.go` 确认 `mgo.For` 在同 key 值变化时会重建节点、`OnDataDrop` 消费后不回退触发 `OnFileDrop`、列表覆盖层已在 `shell_filelist.go:87` 守卫 `NavReady`）。

| 严重级别 | 数量 | 核心风险画像 |
|---|---:|---|
| **P0（阻断 / 崩溃 / 核心功能瘫痪）** | **4** | Linux 实机服务端缓存完全失效；~60 B 畸形 WebP `EXIF` 触发 ~4 GiB OOM 崩溃；Go 后台 goroutine Data Race；`Shutdown` 期间 `WaitGroup.Add` Panic 与伴随会话泄漏 |
| **P1（高危 Bug / 死锁 / 安全不变量违背 / 数据丢失）** | **18** | 缩略图配置清零、侧栏连接点击失效、批处理高亮错色、`thumbhelper` 通道死锁、Rust `flush_outputs` 小信用窗口死锁、GIF/PNG 512 MiB 解码放大炸弹与三缓冲峰值、`helper/build.ps1` 默认环境必崩、`fileWriter.Close` 吞断线错误、覆盖上传非原子破坏原文件、改主机复用旧密码/helper 授权、拖出跨主机串号、NTFS Junction 绕过、远端符号链接预检漏洞、并发上限击穿与误杀、下载弹窗缺 `gen` 校验、多窗指纹框互相误杀、4 个快捷键缺失 |
| **P2（中危缺陷 / 性能退化 / 边界漏洞）** | **18** | 视频流 Range 预读超读近 2 MiB、helper 关闭超时残留远端二进制与不可中断 `join`、缓存写入触发全量 `openat+fstat` 风暴、`openat` 瞬态错误误删缓存与 `mkdirat/setgid` 竞态、`cache_ttl_secs==0` 写入即删与 8192 索引截断、`panic="abort"` 路径跳过清理、ELF64 校验缺口、主预览缺 EXIF 方向、查看窗 Retry 不刷新 Size、私钥读取无上限/无 KeepAlive、拖出误亮上传遮罩与左手鼠标兼容等 |
| **P3（低危瑕疵 / 死代码 / 文档漂移）** | **14** | 表单边框方向写反、过期引导文案、0 字节显示“未知大小”、`CON .txt` 清洗遗漏、假常量时间比较、日志无轮转、死代码与图标表缺口、Rust `source.rs` / `cache.rs` 边角位、`rust-env.ps1` / `test.ps1 --locked` / 未使用 `Hello.max_side` 等 |

---

## 2. 代码库与工程基线指标

### 2.1 代码规模与嵌入资产

| 分类 | 文件数 | 物理行数 | 说明 |
|---|---:|---:|---|
| Go 生产代码（`main.go` + `internal/` 非测试） | 61 | 17,855 | `internal/app` 6,509 行、`internal/ui` 4,565 行、`internal/thumbhelper` 1,975 行、`internal/remote*` 1,538 行、`internal/stream` 959 行 |
| Go 测试代码（`*_test.go`） | 74 | 41,253 | 测试/生产行比约 **2.31 : 1**，测试资产雄厚 |
| 开发验收夹具（`tools/testsftp/`） | 4 | 1,810 | 本地只读 SFTP 验收服务器与校验工具 |
| Rust Helper 源码（`helper/src/`） | 7 | 5,710 | 含模块内单元测试；`cache.rs` 单文件 2,345 行 |
| Rust 集成测试（`helper/tests/`） | 1 | 740 | `protocol_integration.rs` |
| 嵌入 Linux 二进制资产（`internal/thumbhelper/assets/`） | 3 | — | `amd64`: 1,177,200 B；`arm64`: 994,832 B；`manifest.json`: 513 B |

### 2.2 静态检查与覆盖率实测（基线 `1f5ddd3`）

| 检查项 | 结果 | 语句覆盖率 / 备注 |
|---|---|---|
| `go vet ./...` | 通过（0 告警） | — |
| `go tool mygo vet ./...` | 通过（0 告警） | 信号读写与所有权静态检查通过 |
| `go test -cover ./internal/remote` | 通过（0.44s） | **92.4%** |
| `go test -cover ./internal/preview` | 通过（0.52s） | **91.8%** |
| `go test -cover ./internal/stream` | 通过（1.38s） | **91.3%** |
| `go test -cover ./internal/config` | 通过（1.06s） | **89.2%** |
| `go test -cover ./internal/ui` | 通过（3.68s） | **86.6%** |
| `go test -cover ./internal/remote/sftpfs` | 通过（2.80s） | **83.5%** |
| `go test -cover ./internal/app` | 通过（2.75s） | **83.2%** |
| `go test -cover ./internal/thumbhelper` | 通过（1.97s） | **68.1%**（`linux_integration_test.go` 带 `//go:build linux`，Windows 下未编译运行） |
| `go test -race ./...` | **未运行** | 仓库无 CI，Windows 本机缺 CGO 编译器，数据竞态长期无自动防线 |
| `cargo test --offline --locked`（Windows 沙箱） | **未运行** | 本次审核受沙箱隔离限制无法读取工作区外 `D:\Rust\.rustup\settings.toml`；以下 Rust 结论均基于全量源码与 `helper/vendor/` 静态逐行审计 |
| Linux 实机 / 容器运行 `cargo test` & `TestEmbeddedHelperLinux` | **未运行** | 直接漏放 P0-1，且 `linux_integration_test.go:108` 断言自身已过时报错 |

---

## 3. 潜在 Bug 与代码缺陷详细审核

### 3.1 P0 级问题（必须立即修复）

#### [P0-1] Linux `dup(dirfd) + fdopendir` 缺少 `rewinddir`，导致服务端缓存统计归零、LRU 淘汰与「清空缓存」在 Linux 实机 100% 失效

- **位置**：`helper/src/cache.rs:596-630`（`Backend::list_cache_names`）、联动 `helper/src/cache.rs:1215, 1347-1354, 1546, 1624, 1691`；辅证 `internal/thumbhelper/linux_integration_test.go:108, 125, 154`
- **根因与触发路径**：
  1. Linux 下 `list_cache_names()` 通过 `libc::dup(self.entries.as_raw_fd())` 复制目录句柄并交给 `libc::fdopendir(dup_fd)` 遍历 `readdir(dir)`。
  2. 在 POSIX/Linux 内核语义中，`dup` 产生的新文件描述符与原 `self.entries` **共享同一个底层 open file description（含目录读取偏移量）**。
  3. 进程启动执行 `Cache::open_at_with_clock` → `reconcile()`（`cache.rs:1624`）首次调用 `list_cache_names()` 将共享偏移读至目录末尾（EOF）；`closedir(dir)` 仅关闭 `dup_fd`，`self.entries` 的共享偏移**永久停留在 EOF**。
  4. 代码未调用 `libc::rewinddir(dir)`，也未打开独立的目录打开实例，因此**从第 2 次调用 `list_cache_names()` 开始（含 `cleanup_stale_temps`、每次 `store()` 末尾的 `reconcile`、`maintenance_tick` 以及 `clear_names()`）在真实 Linux 上 100% 返回空列表 `[]`**。
  5. 更严重的是，`store()`（`cache.rs:1546`）写入新条目后立即调用 `reconcile()`，`reconcile()` 拿到空 `names` 后直接执行 `self.inventory = new_inventory; self.used_bytes = new_used;`（`cache.rs:1347-1348`），把内存索引瞬间清空并把 `used_bytes` 归零。
- **实际影响**：
  - 在真实 Linux 主机上：设置面板永远显示 `已用 0 B / 256 MiB · 0 项`；
  - `evict_to_budget()` 因 `used_bytes == 0` 永远不执行 LRU 淘汰，服务端磁盘缓存无限膨胀；
  - 用户点击「清空缓存」永远返回“删除 0 项，共 0 B”，磁盘文件一个不删；
  - 过期 `.tmp-*` 临时文件永不回收。
  - **直接铁证**：`internal/thumbhelper/linux_integration_test.go:52-57, 108` 创建了一张全不透明（`A=255`）PNG 却断言 `first.Format == FormatPNG`（Rust helper 实际对不透明图输出 JPEG），且 L125/L154 断言缓存条目 `>=1`，说明该 Linux 集成测试从未在 Linux 实际执行过。
- **修复方案**：
  1. 在 `list_cache_names()` 中改用 `libc::openat(self.entries.as_raw_fd(), c".".as_ptr(), libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC)` 获取**独立 open file description**（不与 `self.entries` 共享偏移且保留 `O_CLOEXEC`，原 `dup()` 会丢弃 `FD_CLOEXEC`），再传入 `fdopendir`，并在每次 `readdir` 前重置 `errno`、返回 `NULL` 后检查 `errno != 0` 识别目录读取错误。
  2. 同步修正 `internal/thumbhelper/linux_integration_test.go:108` 的格式断言（不透明 PNG 应期望 `FormatJPEG`，或改用带半透明像素的 PNG），并在 Linux 容器/CI 中强制运行 `cargo test` 与 `go test ./internal/thumbhelper`。

---

#### [P0-2] ~60 字节畸形 WebP `EXIF` Chunk 可在 Rust Helper 中触发 ~4 GiB 无界内存分配（OOM / `abort` 崩溃 DoS）

- **位置**：`helper/src/image.rs:338-344`；底层依赖链 `helper/vendor/image-0.25.10/src/codecs/webp/decoder.rs:95-101` → `helper/vendor/image-webp-0.2.4/src/decoder.rs:354, 437-485, 622-649`
- **根因与触发路径**：
  1. `helper/src/image.rs:343` 对非 JPEG 图像调用 `decoder.orientation()`，对于 WebP 会进入 `image::codecs::webp::WebPDecoder::orientation()` → `self.exif_metadata()` → `image_webp::WebPDecoder::read_chunk(WebPRiffChunk::EXIF, self.memory_limit)`。
  2. 核查 `helper/vendor/image-webp-0.2.4/src/decoder.rs:354`：`image_webp::WebPDecoder` 默认初始化 `memory_limit: usize::MAX`，且 `image-0.25.10` 的 WebP 适配器从未调用 `set_memory_limit()`。
  3. 在 `read_data()`（`decoder.rs:437-477`）解析 `VP8X` 扩展头时，只要头声明 `EXIF` 标志与 `1×1` 画布（轻松通过 `declared_pixels` 检查），随后构造一个仅 8 字节的 `EXIF` chunk header 并把 `chunk_size` 设为 `0xF000_0000`（~3.75 GiB）：因为底层 reader 是 `Cursor<&[u8]>`，`self.r.seek_relative(chunk_size_rounded as i64)` 越过文件尾仍返回 `Ok`，`self.chunks` 遂记录 `range` 长度 `0xF000_0000`。
  4. 调用 `read_chunk()`（L634）时先执行 `let mut data = vec![0; (range.end - range.start) as usize];` 再 `read_exact`，在真正读取数据之前直接尝试分配 **~3.75–4 GiB** 连续内存。
- **实际影响**：远端任意目录中放置一个 ~60 字节的畸形 `.webp` 文件，用户仅需滚动浏览经过该文件，即可使远端 Linux 主机上的 Rust helper 瞬间 OOM 或在 `panic = "abort"` 下直接 `SIGABRT` 崩溃，跳过错误帧与自清理，连带踢停整个缩略图会话；若远端为低配容器/VPS 甚至触发 OOM Killer。
- **修复方案**：
  1. 立即移除对 WebP 调用 `decoder.orientation()`（仅对 JPEG 解析 APP1 EXIF，或自行解析 RIFF `EXIF` chunk 并严格校验 `chunk_end <= data.len()` 且 `chunk_size <= 64 KiB`）。
  2. 对所有图像格式解码前强制设置严格 `Limits`（见 P1-16），并补充畸形 60 B WebP `EXIF` 回归单测。

---

#### [P0-3] 后台 goroutine 无同步读取 UI 线程独占字段 `a.connCtx`（Go Data Race）

- **位置**：`internal/app/thumbnails.go:835-841`（`RefreshThumbnailCache`）、`internal/app/thumbnails.go:877-883`（`ClearThumbnailCache`）；写点 `internal/app/connection.go:388`（`beginConnect`）
- **根因与触发路径**：
  - `a.connCtx` 是 UI 线程独占字段（无锁/非 atomic），在每次 `beginConnect` 时覆写。
  - 同文件的 `startThumbnailHelper`（`thumbnails.go:593`）和 `startThumbJob`（`thumbnails.go:335`）均在启动 `go func()` 之前于 UI 线程捕获 `a.connCtx`；唯独 `RefreshThumbnailCache` 与 `ClearThumbnailCache` 在 `go func()` 内部才读取 `parent := a.connCtx`。
- **实际影响**：缓存刷新/清空与断线重连并发时触发标准 Go Data Race（双字接口撕裂风险），`-race` 下必报，且可能将新会话的 context 绑定到旧 helper 请求上。
- **修复方案**：在进入 `go func()` 前于 UI 线程捕获 `parent := a.connCtx`（为 nil 则取 `context.Background()`）并以值参数传入闭包。

---

#### [P0-4] `startThumbnailHelper` 迟到回调在 `Shutdown()` 期间调用 `a.background.Add(1)`（`WaitGroup` Panic 风险 + 伴随会话泄漏）

- **位置**：`internal/app/thumbnails.go:595-609`；关联 `internal/app/app.go:652-686`（`Shutdown`）
- **根因与触发路径**：
  1. `startThumbnailHelper` 的后台 goroutine 完成 `a.thumbProvider.Start(ctx, cfg)` 后异步调用 `a.dispatch(...)`，随即执行 `defer a.background.Done()`。
  2. 若此时 `Shutdown()` 正阻塞在 `a.background.Wait()` 且计数刚好归零，UI 线程执行 `dispatch` 回调进入 `if a.closed || ...` 分支且 `sess != nil` 时，第 602 行**再次调用 `a.background.Add(1)`**，触发 `sync.WaitGroup` 并发 `Add` 与 `Wait` 的运行时 panic。
  3. 若 `Shutdown()` 后事件循环已停止、`a.post` 不再执行回调，则迟到的 `sess`（伴随 SSH 连接、远端 helper 进程及临时目录）永不 `Close()`。
- **实际影响**：应用退出或快速断连竞态下发生崩溃 panic，或泄漏伴随 SSH 会话与远端临时二进制。
- **修复方案**：
  1. 在 `a.thumbProvider.Start(ctx, cfg)` 返回后、进入 `a.dispatch` 之前，先在当前后台 goroutine 中检查 `if ctx.Err() != nil { if sess != nil { _ = sess.Close() }; return }`。
  2. 在 `a.dispatch` 回调中，若 `a.closed` 为真，禁止再调用 `a.background.Add(1)`，改用脱离 `a.background` 的清理 goroutine（或由外层直接同步关闭）释放 `sess`。

---

### 3.2 P1 级问题（高危功能失效 / 死锁 / 安全与数据不变量违背）

#### [P1-1] `config.json` 与 `Options.ThumbnailSettings` 全部缩略图配置在初始化时被无条件清零覆盖

- **位置**：`internal/app/app.go:419-425`（`New`）与 `internal/app/thumbnails.go:139-145`（`initThumbnails`）
- **根因**：`app.go:419-424` 解析并校验 `cfg.Thumbnail` 和 `opts.ThumbnailSettings` 后赋值给 `a.thumbSettings = thumbSettings`，紧接着第 425 行调用 `a.initThumbnails()`，而 `thumbnails.go:144` 无条件执行 `a.thumbSettings = thumbhelper.DefaultSettings()`。
- **影响**：`config.json` 中的 `thumbnail` 配置节（`max_side / source_max_bytes / source_max_pixels / timeout_ms / cache_max_bytes / cache_ttl_hours / jpeg_quality`）以及测试/调用方传入的 `Options.ThumbnailSettings` 100% 失效。
- **修复方案**：移除 `thumbnails.go:144` 的覆写（仅当 `a.thumbSettings == (thumbhelper.Settings{})` 时回退默认），并补充配置生效回归测试。

---

#### [P1-2] 左侧栏“已保存的连接”列表点击 100% 失效

- **位置**：`internal/ui/shell_sidebar.go:47-56`；联动 `internal/ui/connections.go:102-113, 175-197`
- **根因**：
  - `shell_sidebar.go:56` 点击事件仅调用 `connUI.loadProfile(profile)`，未设置 `connUI.Open.Set(true)`，也不触发连接。
  - 且 `connections.go:102-107` 在 `connUI.Open` 从 `false` 变为 `true` 时会无条件执行 `c.resetToInitial()`，把表单重置回 `LastConnectionID`，导致即使用户随后手动点“连接”，先前 `loadProfile` 填入的草稿也会立刻被覆盖。
- **影响**：用户点击侧栏任意已保存连接时界面完全无反应，该核心交互入口形同虚设。
- **修复方案**：在 `connectionUI` 中新增 `openProfile(profile config.Connection)`（暂存 `pendingProfile` 并置 `Open.Set(true)`，`Open` watch 优先加载并清空 `pendingProfile`），并在已连接态禁用或提示需先断开。

---

#### [P1-3] 批处理自定义分词器 `tokenizeBatch` 漏发普通文本 token，导致大面积高亮错色

- **位置**：`internal/ui/preview_language.go:238-306`（`tokenizeBatch`）
- **根因**：
  - 核查 MyGo 源码 `github.com/egoist/mygo/ui/syntax.Token`：`Token{End int, Kind TokenKind}` 表示**从上一个 token 的 `End`（或 0）到当前 `End` 的连续区间**。
  - `tokenizeBatch` 在遇到空白（L249-250）、非关键字普通词（L280-283）、独立 `%`/`!`（L270）和 `default`（L301-302）时仅递增 `i`，未在下一个有色 token 前发出 `editor.Token{End: i, Kind: editor.TokenText}`。
  - 此外，L277-279 对 `rem` 注释未校验命令起始位置，行中任意位置出现 `rem`（如 `echo rem`）都会将前面未着色文本及后续整行染成注释。
- **影响**：例如 `echo hello "world"` 会把 `" hello "` 染成字符串色，`set FOO=bar :: note` 会把 `" FOO"` 染成运算符色、`"bar "` 染成注释色。
- **修复方案**：维护 `lastEnd` 与 `emit(start, end, kind)`（当 `start > lastEnd` 先补发 `TokenText`），并维护 `atCmdStart` 状态仅在命令首词识别 `rem`；在 `preview_language_test.go` 补充逐字节区间的精确 token 断言。

---

#### [P1-4] `thumbhelper` 客户端 `readLoop` 存在双向通道阻塞与取消窗口永久死锁风险

- **位置**：`internal/thumbhelper/client.go:254-277, 313-331, 364-376, 483-489`
- **根因**：
  1. **取消窗口 `pc.ch` 永久死锁**：`Thumbnail()` 在 `ctx.Done()` 时先调 `s.sendCancel(id)`（阻塞最长 100ms），此时 `defer s.unregister(id, pc)` 尚未执行；若 `readLoop` 在此期间拿到 `pc` 并遇到 `pc.ch` 满（例如对端发多片小分片超容量 16，或 `CacheStats`/`ClearCache` 容量为 1 时收到多帧），`Thumbnail()` 已返回不再读 `pc.ch`，而 `readLoop` 的 `select { case pc.ch <- ...: case <-s.done: }` 无 per-call 取消信号，导致唯一读循环**永久死锁**。
  2. **同步回写信用（Credit）管道死锁**：`readLoop` 在 L254 同步调用 `s.sendCredit(...)` 阻塞写 `stdin`（拿 `writeMu`）。若对端 helper 或 SSH channel 发送窗口满且正在写 `stdout` 等 Go 端读取，`readLoop` 停在写 `stdin` 上不再读 `stdout`，形成双向管道死锁。
  3. 另：`ClearCache` 在 `ctx.Done()`（L483-488）未发送 `Cancel`（虽然 `CacheClear` 很快，但口径与 `CacheStats` 不一致）。
- **影响**：快速滚动或高吞吐/异常分片时整个缩略图 helper 会话卡死，随后触发超时被判致命失效。
- **修复方案**：为 `pendingCall` 增加 `done chan struct{}`（在 `unregister` 时 `close(pc.done)`），`readLoop` 发送时同时 `select` `<-pc.done`；将 `sendCredit` 聚合后交由独立 writer goroutine 或非阻塞信用队列异步发送，绝不在 `readLoop` 同步阻塞写 `stdin`。

---

#### [P1-5] `sftpfs.fileWriter.Close()` 照搬只读 `fileReader` 逻辑，同步关闭时静默吞掉断线错误且未分类底层 SFTP 错误

- **位置**：`internal/remote/sftpfs/upload.go:225-284`（`startFileClose`、`Close`）
- **根因**：
  1. `startFileClose` L236-240：`if err != nil && (w.ctx.Err() != nil || w.client == nil || w.client.closed.Load() || isConnLost(err)) { err = nil }`。该逻辑从只读 `fileReader` 复制而来：对写句柄而言，正常写完同步 `Close()`（`syncClose == true`）时若发生 `isConnLost(err)`，竟把错误吞掉返回 `nil`！
  2. 若 `file.Close()` 返回 `sftp.StatusError`（如磁盘满/权限错误），未经 `classifySessionError("close", err)` 包装，导致上层 `remote.KindOf` 误判。
  3. 若 `ctx` 取消触发 `initiateClose()` 抢先将 `closeStarted = true` 在后台跑 `file.Close()`，随后 `Close()` 直接返回未写完的 `w.closeErr`（`nil`）。
- **影响**：写入落盘 `CLOSE` 阶段断线被误报为关闭成功；上层错误分类与断线识别失准。
- **修复方案**：`syncClose == true` 且 `w.ctx.Err() == nil` 时**绝不**吞掉 `isConnLost(err)`，并将非 nil 关闭错误统一经 `classifySessionError("close", err)` 分类返回；记录 `closeDone chan struct{}` 确保同步 `Close()` 在 `ctx` 未取消时准确返回真实关闭结果。

---

#### [P1-6] 拖入上传覆盖同名文件时先 `Remove` 再 `Rename` 破坏原子替换，且覆盖远端目录必败、目录覆盖漏判断线

- **位置**：`internal/app/upload.go:555-564`（`uploadOneFile`）、`internal/app/upload.go:401-412`（`runUploadBatch`）
- **根因**：
  1. 尽管 `sftpfs.Client.Rename` 已优先调用原子替换的 `PosixRename`，`uploadOneFile` 在 `overwrite == true` 时仍先无条件 `uploader.Remove(ctx, target)` 删除原文件，再 `uploader.Rename(ctx, temp, target)`。若 `Remove` 后 `Rename` 失败（取消/断线/错误），原目标已被删除且临时文件被 `removeTemp()` 删除，**永久丢失原文件**，违背“未完成的上传不得破坏已存在的目标文件”。
  2. 当上传普通文件与远端**同名目录**冲突并经用户确认「覆盖并上传」后，`uploadOneFile` 调用的 `sftp.Remove`（`SSH_FXP_REMOVE`）对目录必然失败（需删除目录，但当前 `UploadFS` 未区分/未支持），导致用户确认覆盖后仍报错。
  3. `runUploadBatch:403` 目录覆盖文件的 `Remove` 失败时，未检查 `remote.IsDisconnect(rerr)` / `ctx.Err()`，断线后仍继续循环后续操作。
- **影响**：覆盖上传中途断线/取消存在真实数据丢失风险；文件覆盖目录功能不可用；断线状态未及时收口。
- **修复方案**：`uploadOneFile` 优先直接 `uploader.Rename(ctx, temp, target)`（走 `PosixRename` 原子替换）；仅当服务端不支持 `posix-rename` 导致重命名冲突失败且 `overwrite == true` 时才回退 `Remove` + `Rename`；对文件覆盖远端目录场景需明确产品边界（要么明确提示“不能用文件覆盖同名目录”禁止覆盖，要么仅允许空目录 `RemoveDirectory` 并校验）；`runUploadBatch:403` 补齐断线与取消早退。

---

#### [P1-7] 编辑已保存连接修改主机/端口/用户名时，错误复用旧主机密码且未经同意继承缩略图 helper 授权

- **位置**：`internal/app/connection.go:93-103`（`SubmitConnection`）
- **根因**：
  1. `canReusePassword := canReuse && existing.AuthMethod == config.AuthPassword` 未校验 `Host / Port / Username` 未变化（对比第 103 行对私钥口令刻意检查了 `KeyPath`）。修改目标主机且密码留空时，会把原主机的密码静默发往新主机。
  2. L94-97 无条件继承 `existing.ThumbnailsEnabled` 和 `existing.ThumbnailsBuildID`。修改主机或将用户名改为 `root` 后，新主机未经显式同意即自动部署执行 helper。
- **影响**：凭据跨主机泄露风险；违背 AGENTS.md“helper 按连接显式同意后才部署、拒绝 root”的安全不变量。
- **修复方案**：定义 `sameTarget := existing.Host == profile.Host && existing.Port == profile.Port && existing.Username == profile.Username`；目标变更或新用户名为 `root` 时禁止复用旧密码并重置 `ThumbnailsEnabled = false`、`ThumbnailsBuildID = ""`。

---

#### [P1-8] 拖出暂存缓存键不含连接身份且断线不清理（跨主机串号），异步回调缺 `gen` 校验与切片拷贝

- **位置**：`internal/app/dragout.go:62-64, 91-136, 173-213`；联动 `internal/app/connection.go:743-774`（`stopActiveWork`）
- **根因**：
  1. `dragStageKey` 仅拼接 `Path + Size + ModTime.UnixNano()`，不含连接/主机标识；`Disconnect()` / `beginConnect()` / `handleTransportError()` 均不重置 `a.dragStage.items`。
  2. `EnsureDragOut` 后台等待完成后的 `a.dispatch` 回调（L174, L205）只判 `!a.closed`，**未检查 `gen == a.gen && a.Phase.Peek() == PhaseConnected`**。
  3. 后台 goroutine（L190）直接读取调用方传入的 `entries` 切片而未在入口 `slices.Clone`。
- **影响**：从主机 A 拖出文件（如 `/etc/hostname`、空文件或同镜像配置文件），切换连接主机 B 后拖出同路径同元信息文件，会**直接把主机 A 的本地暂存副本拖给桌面**；断线瞬间可能错误拉起原生拖拽。
- **修复方案**：`dragStageKey` 加入连接/代次标识（或在 `stopActiveWork` 中清空 `s.items` 索引，保留已交付 Explorer 的磁盘副本至 Shutdown）；入口 `entries = slices.Clone(entries)`；回调校验 `!a.closed && gen == a.gen && a.Phase.Peek() == PhaseConnected`。

---

#### [P1-9] `IsStagedDragPath` 在 Windows 上大小写/短路径敏感，且 `StartUploadDrop` 缺失防回传兜底

- **位置**：`internal/app/dragout.go:328-344`、`internal/app/upload.go:100-134`
- **根因**：
  1. Go 的 `filepath.Rel(root, p)` 在 Windows 上路径段区分大小写，且 Windows `%TEMP%` 常为 8.3 短路径（如 `ADMINI~1`），Explorer 拖回路径常展开为长路径或盘符大小写不同，导致 `IsStagedDragPath` 误返 `false`。
  2. 防回传仅在 UI 层 `internal/ui/upload.go:157` 过滤，`App.StartUploadDrop` 自身未校验。
- **影响**：违背“应用自己的暂存副本拖回本应用必须忽略，不得重新上传”的不变量。
- **修复方案**：在 `IsStagedDragPath` 对 `root` 和 `p` 先 `filepath.Abs` + 尽力 `filepath.EvalSymlinks`（消除 8.3 短路径），Windows 下按小写比对前缀；并在 `App.StartUploadDrop` 入口强制过滤 `a.IsStagedDragPath(p)`。

---

#### [P1-10] Windows NTFS Directory Junction / Mount Point 绕过上传符号链接过滤，且未拦截根路径 `\`

- **位置**：`internal/app/upload.go:614-631, 664-676, 681-686`
- **根因**：
  1. 自 Go 1.23 起（本项目 Go 1.27.3），Windows 上 `os.Lstat` 对 NTFS Directory Junction / Volume Mount Point 设置 `os.ModeDir | os.ModeIrregular`，**不再设置 `os.ModeSymlink`**。`buildUploadPlan` 与 `walkUploadDir` 仅检查 `os.ModeSymlink`，下一分支直接 `case info.IsDir():`，会把 Junction 当普通目录递归上传。
  2. 拖入 Windows 盘符根（如 `C:\`）时，`filepath.Base(filepath.Clean("C:\\"))` 返回 `\`，`validUploadName` 仅拒绝 `/` 与 `\x00`、未拒绝 `\`，导致在远端尝试创建名为 `\` 的目录并递归扫描整盘。
- **影响**：循环 Junction 可导致无限递归直至内存/路径耗尽，或意外上传重解析点指向目录；拖入盘符根触发异常上传。
- **修复方案**：将跳过分支改为 `case info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0:`；`validUploadName` 增加拒绝 `\`（`strings.ContainsAny(name, "/\\\x00")`）。

---

#### [P1-11] 上传预检 `Stat` 跟随远端符号链接，且批次内重名与 TOCTOU 可静默覆盖

- **位置**：`internal/app/upload.go:597-634, 688-719`
- **根因**：
  1. `uploadTargetConflicts` 调用 `fs.Stat(ctx, target)`（跟随符号链接）：远端存在悬空符号链接时 `Stat` 报 `KindNotExist`，预检误判无冲突后被 `PosixRename` 直接覆盖；远端存在指向外部目录的符号链接（如 `link -> /etc`）时，拖入同名目录 `link` 会被静默合并并写入外部目标目录。
  2. 从 Windows 搜索视图等场景同时拖入两个不同本地目录但同名的文件时，`buildUploadPlan` 未对 `rel` 去重，后者会静默覆盖前者。
  3. `overwrite == false` 时，预检后远端新出现同名文件会被 `sftpfs.Rename` 的 `PosixRename` 静默覆盖。
- **影响**：未经用户确认覆盖远端符号链接或新文件，或经符号链接越界写入其他目录。
- **修复方案**：在 `UploadFS` 补充 `Lstat` 预检区分真实目录与符号链接（符号链接不可静默合并）；`buildUploadPlan` 检测重复 `rel`；`overwrite == false` 时优先使用不覆盖目标的标准 SFTP `Rename`（或在重命名前拒绝覆盖）。

---

#### [P1-12] 缩略图快速滚动击穿并发上限 2 并级联误杀 helper 会话，`StatusBusy` 被永久拉黑

- **位置**：`internal/app/thumbnails.go:289-306, 335, 422-435`、`internal/thumbhelper/client.go:368-371`、`helper/src/engine.rs:22-24, 347`
- **根因**：
  1. `retireThumbJob` 在取消 `job` 后立刻 `a.thumbRunning--` 并立即 `scheduleThumbnails()` 启动新任务，但远端 Rust helper 仅有 2 个 worker 线程且 `DynamicImage::from_decoder` 不可中断。
  2. 快速滚动导致大量请求涌入远端队列（`MAX_QUEUE=16`）排队；后续可见项等待 + 解码总耗时极易超过 Go 侧 `Timeout + 800ms = 2.8s`，触发 `context.DeadlineExceeded` → `client.go:368` 判 `FatalError` → `handleThumbnailFatal` **直接永久停用整个缩略图助手**。
  3. 队列满时 Rust 返回 `Status::Busy`，Go 侧 `finishThumbJob`（L431-432）将其写入 `a.thumbFailed` 永久拉黑，正常图片从此只显示原图标直到刷新。
- **影响**：大图目录下快速滚动极易导致缩略图助手闪断停用或部分图片永久丢失缩略图。
- **修复方案**：将并发上限 2 绑定到后台 `sess.Thumbnail` 真实返回（使用容量 2 的信号量或在 `finishThumbJob` 统一释放），不在 `retireThumbJob` 提前释放槽位；`finishThumbJob` 收到 `StatusBusy` 或 `StatusCanceled` 时**不得**写入 `a.thumbFailed`，应允许重新调度。

---

#### [P1-13] 下载保存对话框异步回调缺失连接代次（`gen`）校验且无防重入

- **位置**：`internal/ui/shell.go:149-175`（调用 `internal/app/download.go:179-200`）
- **根因**：`startDownloadDialogForEntry` 在 goroutine 中阻塞 `mygo.Dialog.Save`，Post 回主线程直接调 `a.StartDownloadEntry(entry, path)`，未核对打开弹窗前的会话代次 `gen`（直接违背 `AGENTS.md` 第 194 行约束）；且连续点击可弹出多个并发系统保存框。
- **影响**：打开保存框期间断线并切换到主机 B，用户确认保存后将静默从主机 B 下载主机 A 的同名路径文件（如 `/etc/hosts`、`.env`）。
- **修复方案**：在 `App` 暴露 `SessionGen() uint64` 或提供 `StartDownloadEntryForGen(gen, entry, dest)`，弹窗前捕获 `gen`，回调时校验一致；增加保存框打开中的防重入标志。

---

#### [P1-14] 多浏览窗口同时弹出“主机指纹确认”模态框，关闭冗余窗直接拒连

- **位置**：`internal/ui/connections.go:119-141`、`internal/ui/shell.go:53-54, 62-66`
- **根因**：每个浏览窗的 `browserRoot` 都创建了 `connectionUI` 并监听全局 `a.PendingHostKey`，未像 `uploadUI` 那样按发起窗口 `WindowID` 隔离；且 `connectionUI` 缺少 `close()` 清理。
- **影响**：多窗口下连接未知主机时所有浏览窗同时弹出指纹确认框；用户在多余窗口按 `Esc` 或点遮罩关闭，会触发 `AnswerHostKey(false)` 直接中止连接。
- **修复方案**：参照 `uploadUI`，为 `HostKeyRequest` 增加 `WindowID`（由发起窗传入，启动自动连接归属当前首窗），仅匹配窗口弹出；补齐 `connectionUI.close()` 并在 `shell.go` 的 `OnCleanup` 调用。

---

#### [P1-15] 工具栏提示的 4 个导航快捷键（`Alt+←`、`Alt+→`、`Alt+↑`、`F5`）从未注册

- **位置**：`internal/ui/shell_toolbar.go:81-96`；对比 `internal/ui/tabs.go:175-185`
- **根因**：4 个按钮的 Tooltip 均明确标注快捷键，但全仓仅注册了 `Ctrl+T`、`Ctrl+W`、`Ctrl+L` 与预览窗 `Esc`，上述 4 个快捷键无任何绑定代码。
- **影响**：核心文件管理器快捷键全部失效，与界面提示不符。
- **修复方案**：在 `shellToolbar` 或 `browserShortcuts` 中注册 `Alt+Left`、`Alt+Right`、`Alt+Up`、`F5`（仅在已连接且 `tab != nil` 时触发）并补充 `ui.Tester` 回归测试。

---

#### [P1-16] Rust 图片解码未设 `Limits` 导致 GIF/PNG 512 MiB 内存放大炸弹，且全分辨率旋转与三份全图缓冲共存

- **位置**：`helper/src/image.rs:307-411`；底层依赖 `helper/vendor/image-0.25.10/src/codecs/{gif,png}.rs`、`helper/vendor/png-0.18.1/src/decoder/stream.rs:1726`
- **根因**：
  1. **GIF 首帧绕过 32 MP 上限**：`image.rs` 仅检查逻辑屏幕尺寸（`1×1` 即可放行），但首帧 Image Descriptor 可独立声明 `11000×11000`（约 484 MiB，低于 `image` crate 默认 512 MiB `Limits`），直接绕过 32 MP 防护。
  2. **PNG 辅助块预检前 512 MiB 膨胀**：`into_decoder()` 在 `declared_pixels` 校验**之前**即调用 `png::Decoder::read_info()`，默认解压 `iCCP` / `zTXt` / `iTXt` 压缩块，单个 ~500 KiB 的 `1×1` 恶意 PNG 即可解压出 512 MiB 内存。
  3. **全尺寸旋转与三缓冲并发峰值**：`apply_orientation()` 在缩略图缩放之前对完整 32 MP 图像执行像素搬运；且 L368 `rgba_full` 作用域跨整个 `if/else`，当检测到图像全不透明进入 `else` 分支调用 `decoded.to_rgb8()`（L395）时，`decoded` + `rgba_full` + `rgb8` 三份全尺寸图同时驻留，单 worker 峰值可达 ~480 MiB（16-bit RGBA 更高，2 worker 并发逼近 1 GiB）。
- **影响**：在内存受限的 Linux 主机上，单个构造的 GIF/PNG 或两张合法 32 MP 大图即可触发 OOM。
- **修复方案**：
  1. 给 `ImageReader` 显式配置严格 `Limits`（`max_image_width/height` 与 `max_alloc` 绑定 `source_max_pixels`）。
  2. 针对 PNG 配置 `set_ignore_iccp_chunk(true)`、`set_ignore_text_chunk(true)` 与 `Transformations::STRIP_16`；针对 GIF 在解码前校验首帧尺寸 ≤ `source_max_pixels`。
  3. 仅在无 alpha 或完成 alpha 扫描后直接消耗所有权（`into_rgba8()` / `into_rgb8()`，不保留额外拷贝），并改为**先缩放至 ≤128 px 再执行 `apply_orientation()`**（同时把内存与 CPU 开销降低 3 个数量级）。

---

#### [P1-17] Rust `flush_outputs()` 未按剩余 `outstanding_credit` 裁切分片，客户端信用窗口 `< 65516 B` 时协议永久死锁

- **位置**：`helper/src/engine.rs:385-395`；对比协议规范 `docs/THUMBNAIL_HELPER_PROTOCOL.md:91-98`
- **根因**：`flush_outputs()` 先以固定上限计算 `chunk_len = remaining.min(MAX_THUMB_DATA_BYTES)`（`65468` B，加 48 B 头即 `65516` B），再判断 `if payload_len > self.outstanding_credit { break; }`，未根据当前剩余 `outstanding_credit` 缩小本次 `chunk_len`。
- **影响**：虽然当前 Go 客户端默认初始信用为 2 MiB，但一旦并发在途未归还信用导致剩余信用跌落到 `48 < credit < 65516`（或任何协议合规客户端授予较小信用窗口），服务端永远 `break` 不发帧、客户端永远等数据帧再补发信用，形成**协议级永久死锁**。
- **修复方案**：当 `self.outstanding_credit > THUMB_DATA_HEADER_LEN as u32` 时，将 `chunk_len` 进一步钳位为 `remaining.min(MAX_THUMB_DATA_BYTES).min((self.outstanding_credit as usize) - THUMB_DATA_HEADER_LEN)`；补充小信用窗口（如 4 KiB）分片传输集成测试。

---

#### [P1-18] `helper/build.ps1` 在未设置 `$env:CARGO_HOME` 的默认 Windows 环境必崩，且 `RUSTFLAGS` 存在空格路径与环境变量覆盖缺陷

- **位置**：`helper/build.ps1:14-27`
- **根因**：
  1. L25 `Join-Path $env:CARGO_HOME 'registry\src'` 未做空值判断；在默认 Windows Rust 安装环境下 `$env:CARGO_HOME` 为空，配合脚本顶部 `$ErrorActionPreference = 'Stop'` 直接抛终止异常构建失败。
  2. 脚本通过 `$env:RUSTFLAGS` 传入 `--remap-path-prefix`；若工作区或 Cargo 路径包含空格会被错误拆分为多个参数；且若宿主环境已设置 `$env:CARGO_ENCODED_RUSTFLAGS`，Cargo 会完全静默忽略 `$env:RUSTFLAGS`，导致路径脱敏失效。
- **影响**：标准 Windows 开发机或含空格目录直接无法执行 `helper/build.ps1` 重建嵌入式 Linux helper。
- **修复方案**：`$cargoHome = if ($env:CARGO_HOME) { $env:CARGO_HOME } else { Join-Path $env:USERPROFILE '.cargo' }`；改用 `0x1f` 分隔的 `$env:CARGO_ENCODED_RUSTFLAGS` 并显式清理 `$env:RUSTFLAGS`。

---

### 3.3 P2 级问题（中危缺陷 / 性能与内存退化 / 边界漏洞）

#### [P2-1] 视频流 `prefetchReader.windowEnd` 仅匹配段起点，导致所有 >64 KiB 的 Range 尾块超读近 2 MiB

- **位置**：`internal/stream/prefetch.go:317-353`
- **根因**：`windowEnd(pos)` 仅检查 `sp.start == pos`。由于首次填充 `streamPrefetchInitial = 64 KiB`，对于任何长度 >64 KiB 的 Range 请求（例如 `Range: bytes=0-2621440`，2.5 MiB），从第 2 次 `fill()`（`pos = 65536`）开始 `pos != sp.start`，`windowEnd` 恒返回 `-1`，退化为按整文件大小截断，导致尾块向远端 SFTP 多读最多近 2 MiB 无用流量。
- **修复方案**：当 `pos >= sp.start && pos < sp.start+sp.length` 时匹配当前所在 span（多段重叠时取最匹配/有序推进的当前 span 终点），确保所有续读块严格止于当前 span 尾端。

#### [P2-2] Helper 关闭超时先关 SSH 导致远端清理必然失败，且非 0 退出不自清理（远端残留 1.1 MB 二进制）

- **位置**：`internal/thumbhelper/transport.go:256-267`（`embeddedSession.Close`）、`helper/src/main.rs:151-153`
- **根因**：
  1. 若 helper 忙于解码超过 700 ms，`Close()` 超时分支先执行 `_ = s.ssh.Close()` 切断整个伴随 SSH 连接，再执行 `s.install.cleanup()`，此时 `s.sftp` 已断，清理 100% 静默失败。
  2. `main.rs:151` 仅在 `code == 0` 时调用 `cleanup_session_install`，协议错误或 stdout 断开（`code == 2 / 3`）退出时不会自清理。
- **修复方案**：Linux 允许 unlink 正在运行的二进制，应先调 `s.install.cleanup()`（或先 `process.Signal(ssh.SIGKILL)` + `process.Close()` 后通过仍存活的 `s.sftp` 清理），最后再关 `s.sftp` 与 `s.ssh`；Rust `main.rs` 无论退出码为何（只要不是参数错误）均执行 `cleanup_session_install`。

#### [P2-3] Rust 服务端缓存每次 `store()` 持全局锁全量扫描最多 8,192 项，触发系统调用风暴

- **位置**：`helper/src/cache.rs:632-665, 1354, 1545-1547`
- **根因**：每次写入 1 张缩略图，`store()` 在持有 `Cache.inner` 全局 `Mutex` 期间都会调用 `reconcile(now, 8192, 0)`（对每个已存在条目执行 `openat` + `fstat` + `close` 而非轻量 `fstatat`）+ `cleanup_stale_temps` 再全量 `readdir`。缓存存有数千项时，浏览目录一次写入 50 张缩略图将产生数十万次系统调用，阻塞另一个 worker 线程与主循环并诱发客户端超时断连。
- **修复方案**：`store()` 不应每写一次就全量 `reconcile`，仅按内存 `used_bytes > max_bytes` 触发 `evict_to_budget()`，将跨进程 `reconcile` 与 `cleanup_stale_temps` 收敛到低频 `maintenance_tick`；`stat_existing` 改为 `fstatat(..., AT_SYMLINK_NOFOLLOW)` 避免逐文件 `openat+close`。

#### [P2-4] Rust `WorkerPool::shutdown()` 无限等待不可中断解码线程，拖垮关闭超时与远端清理

- **位置**：`helper/src/engine.rs:114-116, 596-601`
- **根因**：worker 解码过程完全不可中断，`WorkerPool::shutdown()` 无条件阻塞在 `handle.join()`；当收到 `Shutdown` 或 EOF 时若有大图正在解码，进程无法在 Go 客户端 700 ms 关闭窗口内退出，连带触发 P2-2 远端二进制残留。
- **修复方案**：在 `image.rs` 包装带取消/超时检查的 `CheckedCursor` 供解码器 `Read` 时周期性中止；同时给 `WorkerPool::shutdown()` 设定有限等待上限后快速收尾退出。

#### [P2-5] 主图片预览未处理 JPEG EXIF Orientation，与缩略图方向不一致

- **位置**：`internal/preview/image.go:91-141`
- **根因**：Rust 缩略图 helper 解析并应用了 JPEG APP1 EXIF Orientation（1..8），而 Go 主预览直接调标准库 `image.Decode` 未读取 EXIF。
- **影响**：手机竖拍照片在文件列表/大图标网格里方向正常，双击放大查看窗却旋转 90°/180°/270°。
- **修复方案**：在 `internal/preview/image.go` 解析 JPEG APP1 EXIF Orientation（约 60 行纯 Go 代码，无新依赖），解码后（或降采样后）应用对应旋转/翻转并据此报告原始 `Width/Height`。

#### [P2-6] 图片/视频查看窗 `Retry()` 沿用旧列表 `entry.Size`，远端文件变化后重试永久失败

- **位置**：`internal/app/preview.go:259-373, 448-455`
- **根因**：`v.reload()` 始终使用打开查看窗时缓存的 `v.entry.Size`。若远端图片变小，`readAtFull` 永报 `io.ErrUnexpectedEOF`；变大则截断报损坏；视频流亦沿用旧 `Size`。
- **修复方案**：在 `v.Retry()`（`reload(true)`）时先在后台 `fs.Stat(ctx, entry.Path)` 刷新当前文件大小（仍受 `ImageMaxBytes` 上限约束）后再读取或激活视频流。

#### [P2-7] 连接迟到返回 `Shutdown` 后泄漏、UI 线程同步 `closer.Close()`、下载读取子 goroutine 脱离 `WaitGroup`

- **位置**：`internal/app/connection.go:424-437, 731-739`、`internal/app/download.go:347-350, 386-399`
- **根因**：`beginConnect` 仅在 `dispatch` 回调关闭过期连接（`Shutdown` 停队列后泄漏）；`closeSession` 在 UI 线程同步调用 `sessionCloser.Close()`；下载流水线的 2 个 `ReadAt` 子 goroutine 未等待退出即结束 `a.background.Done()`。
- **修复方案**：`beginConnect` 后台先判 `ctx.Err() != nil` 立即关闭连接；非 `Shutdown` 路径的 `closeSession` 异步关闭 `closer`；下载流水线用局部 `sync.WaitGroup` 在 `remoteReader.Close()` 后等待子读取退出。

#### [P2-8] 私钥读取无大小上限与未清零、SFTP `List` 未防御异常含 `/` 文件名、缺 SSH 应用层 KeepAlive

- **位置**：`internal/remote/sftpfs/sftpfs.go:275, 335-348, 408-416`、`internal/thumbhelper/transport.go:343-355`
- **根因**：
  1. 两处 `os.ReadFile(cfg.KeyPath)` 无文件大小限制（误选大文件直接 OOM）且解析后未 `clear(keyBytes)`。
  2. `List()` L410-414 未过滤异常 SFTP 服务端返回的含 `/` 或 `\x00` 文件名，`path.Join(abs, name)` 可导致 `Entry.Path` 越出当前目录。
  3. 仅设置 TCP KeepAlive（30s 探测间隔，Windows 默认数分钟才断），无应用层 SSH `keepalive@openssh.com`，NAT/防火墙静默回收连接后无主动感知，反复切换目录取消时阻塞的 `callWithContext` worker goroutine 会累积直到手动断开。
- **修复方案**：私钥文件读取加 1 MiB 上限并在解析后 `clear(keyBytes)`；`List()` 跳过 `strings.ContainsAny(name, "/\x00")`；可选增加低频 SSH keepalive 探测（如 30s 间隔、连续 3 次无响应主动关闭连接触发 `KindDisconnected`）。

#### [P2-9] `thumbhelper` 超长路径判死整个会话 & 握手失败 `process.Wait()` 无超时阻塞

- **位置**：`internal/thumbhelper/client.go:339-356`、`internal/thumbhelper/transport.go:164-184`
- **根因**：`Thumbnail()` 未检查 `24+len(req.Path) > MaxPayloadSize`，超长路径导致 `WriteFrame` 报错后调用 `s.fail(err)` 直接杀掉整个 helper 会话；`transport.go:168` 握手协议错误（未达 15s 超时）时 `sshClient` 尚未关，`_ = process.Wait()` 可能卡死直到 `startCtx` 超时。
- **修复方案**：`Thumbnail()` 先校验 `24+len(req.Path) <= MaxPayloadSize`，超限返回单张 `StatusInvalidRequest`；`transport.go:165` 握手失败分支先关 `sshClient` 或带短超时等待 `process.Wait()`。

#### [P2-10] 缩略图管理器 3 处防御性缺陷（nil 解引用、解码无 recover/bounds 校验、缓存字节计数漂移）

- **位置**：`internal/app/thumbnails.go:182-186, 372-394, 448-457`
- **根因**：
  1. `ThumbnailRowVisible` 先执行 `a.thumbNextView++` 再判断 `if a == nil`。
  2. `decodeThumbnail` 未 `defer recover()` 隔离畸形图解码 panic，未校验未知 `res.Format`、解码后实际 `decodedFormat` 与 `img.Bounds()`。
  3. `storeThumbnail` 覆写已有 key 时未扣减旧项 `bytes`，导致 `a.thumbCacheBytes` 虚增。
- **修复方案**：调整判空顺序；补齐 `recover()` 与解码后格式/尺寸校验；覆写前扣减旧项字节数。

#### [P2-11] `Shutdown()` 与 `RemoveBrowserWindow` 清理缺口

- **位置**：`internal/app/app.go:652-693`、`internal/app/browser.go:450-476`
- **根因**：`Shutdown()` 未显式置空 `uploadActive`/`uploadQueue`、`stream.Close()` 排在 3 秒 `background.Wait()` 之后、若等待超时后 `cleanupDragStaging()` 与在途 `stageDragFile` 竞争可能重建孤儿临时目录；`RemoveBrowserWindow(w)` 未主动拒绝属于 `w.ID` 的未决 `UploadPrompt`（隐式强依赖 UI 层 `uploadUI.close()`）。
- **修复方案**：`Shutdown` 提前关闭 `stream`、显式清理上传状态并给 `dragStager` 增加 `closed` 标记防重建；`RemoveBrowserWindow` 主动调用 `AnswerUploadPrompt(false)`。

#### [P2-12] 状态机与边界校验集合缺陷

- **位置与根因**：
  1. `internal/preview/text.go:112`：`knownSize && size > TextLimit` 未校验实际读满 `TextLimit`，文件在预览前缩小遇正常 EOF 时误报 `Truncated: true`。
  2. `internal/app/preview.go:516-520`：`readAtFull` 未校验 `n < 0 || n > len(chunk)`，异常 `ReaderAt` 可致切片越界 panic；`runPreviewTask:452` 缺少 `ImageMaxBytes` 兜底。
  3. `internal/app/navigation.go:143-230`：`OpenAddress / Back / Forward / Up / Refresh / GoHome / GoRoot` 漏检 `t.closed`，调用已关闭标签会改写历史栈与信号。
  4. `internal/app/pure.go:20-36`、`browser.go:184-194`、`navigation.go:119-127`：远程路径规范化入口未拒绝 NUL 字节 `\x00`（与 `config.CanonicalQuickAccessPath` 不一致）。
  5. `internal/app/connection.go:554-560`：`makeHostKeyPrompt` 的 `ctx.Done()` 回调未检查 `a.closed`，可能违背 `Shutdown` 不写信号契约。
  6. `internal/app/preview_open.go:310-320, 173`：`abandonPreviewListeners` 逐个取消 batch 存在极小共享 probe 漏跑窗口；`requestPreview` 漏判 `a.sessionFS == nil`。
- **修复方案**：逐项补齐上述防御校验（改动均在 1–5 行内）。

#### [P2-13] 拖拽交互 3 处缺陷（自拖出误亮上传遮罩、`emptyDrag` 竞态、左手鼠标不兼容）

- **位置**：`internal/ui/shell.go:98-115`、`internal/ui/filedrag.go:73-166`、`internal/ui/filedrag_windows.go:12-20`
- **根因**：
  1. 从本应用拖出文件经过本窗口根列时，`OnDataDragOver` 未排除本应用暂存文件（`IsStagedDragPath`），误亮“松开以上传到当前目录”全屏覆盖层；且 `dropOver` 缺断开/切标签自动复位。
  2. `fileDragController` 用共享布尔 `d.emptyDrag` 串联即时空拖拽与异步 `startNativeDrag`，L74 提前返回漏设 `emptyDrag = true`，且异步暂存极快完成时与空拖拽 `Done` 回调存在乱序竞态。
  3. `filedrag_windows.go` 直接调 `GetAsyncKeyState(VK_LBUTTON)` 读取物理左键，未检查 `GetSystemMetrics(SM_SWAPBUTTON)`，左手鼠标用户异步拖出永远被误判为已松手。
- **修复方案**：`OnDataDragOver` 过滤本应用暂存路径并加阶段/标签 watch 复位 `dropOver`；改用按 `seq` 绑定的独立 `Done` 回调替代共享 `emptyDrag`；`filedrag_windows.go` 根据 `SM_SWAPBUTTON` 切换 `VK_RBUTTON` / `VK_LBUTTON`。

#### [P2-14] 原生 UI 窗口与组件生命周期缺陷集

- **位置与根因**：
  1. `internal/ui/preview_controller.go:54-60`：`setFullScreen` 在回调时动态调 `mygo.CurrentWindow()`，跨窗口断开触发退出全屏会操作错误窗口。应在构造时捕获所属查看窗 `win`。
  2. `internal/ui/connections.go:306-329`：`browseKeyFile` 异步回调缺 `draftSeq` 校验且无防重入，切换编辑其他连接后旧选择框返回会静默覆盖新连接的 `keyPath`。
  3. `internal/ui/shell_toolbar.go:101-135`：地址栏外层 `Row` 始终挂 `OnClick(startEdit)`，编辑态误点内边距会先 `OnFocusLeave` 清空草稿再 `startEdit` 重置回当前路径。应把 `OnClick` 移至面包屑分支。
  4. `internal/ui/windows.go:218-223`：`detachTab` 将负坐标钳位为 `0`，破坏位于主屏左侧/上方副屏的标签拖出定位。
  5. `internal/ui/windows.go:105-121, 167-170, 290-303, 386-389`：`originLocked` 持 `m.mu` 调用原生窗口 API（存在锁重入风险）；`NewWindow` 返回后未判 `IsDestroyed()` 直接写 map；`closeBrowserWindow` 先删 map 再关窗。
  6. `internal/ui/settings.go:368-444`：整个 `statusPanel`/`cachePanel` 挂在 `DynamicOn(ThumbnailState)` 下，缓存计数每次刷新都销毁重建整片子树导致丢焦点；且 `!st.Active` 时“刷新用量/清空缓存”未禁用。

#### [P2-15] Rust 缓存 `openat` 瞬态错误误删有效缓存 + 并发初始化目录权限竞态

- **位置**：`helper/src/cache.rs:427-447, 474-521, 632-665, 1420-1427`
- **根因**：
  1. `openat` 缺少 `EINTR` 重试，且将 `EMFILE` / `ENFILE` / `ENOMEM` 等瞬态资源错误归类为 `Unsafe`，导致 `lookup` / `reconcile` 在 FD 紧张时主动 `unlinkat` 删除完好的缓存文件。
  2. 多进程首次并发创建缓存目录时，`mkdirat` 后到 `fchmod(0o700)` 前存在极短时间窗（或在 `setgid` 父目录下继承 `0o2700`），并发对端校验到权限非 `0o700` 会永久降级禁用缓存。
- **修复方案**：区分 `Unsafe`（符号链接/属主/类型不符）与瞬态 `Io` 错误（不删文件，且对 `EINTR` 重试）；目录校验仅拒绝 group/other 写/读/执行位（`mode & 0o077 != 0`）并对 `mkdirat` 竞态允许一次重试。

#### [P2-16] Rust 缓存 `cache_ttl_secs == 0` 写入即删抖动 + `MAX_RECONCILE_ENTRIES=8192` 截断初始索引

- **位置**：`helper/src/protocol.rs:367`、`helper/src/cache.rs:1206-1355, 1450, 1546, 1623`
- **根因**：
  1. 协议允许 `Hello.cache_ttl_secs == 0`，但 `cache.rs` 未将其视为“禁用缓存”或“永不过期”，导致每次 `store()` 完成临时文件写入 + `fsync` + 原子重命名后，立即在淘汰检查中被判定已过期而删除。
  2. `MAX_RECONCILE_ENTRIES = 8192` 远小于默认 256 MiB 缓存可容纳的 30,000+ 张缩略图，重启时初始 `reconcile` 提前截断，导致上报的 `CacheStats` 严重偏低且超出 8192 项的部分脱离 LRU 预算管理。
- **修复方案**：明确 `cache_ttl_secs == 0` 语义（拒绝或按禁用持久化处理）；放宽或分页扫描启动期 `reconcile` 上限以覆盖全量缓存条目。

#### [P2-17] `panic = "abort"` 下 `eprintln!` / 线程启动 `.expect()` / 时间戳溢出触发 `SIGABRT` 跳过错误帧与自清理

- **位置**：`helper/Cargo.toml:31`、`helper/src/main.rs:119, 129, 136`、`helper/src/engine.rs:85, 632, 659, 667, 680, 687`、`helper/src/cache.rs:413`
- **根因**：Release Profile 启用 `panic = "abort"`；当 stderr 管道断开导致 `eprintln!` 写 `EPIPE`、受限容器下 `thread::Builder::spawn().expect()` 失败或极端 `mtime` 导致 `UNIX_EPOCH + Duration` 溢出时，进程直接 `SIGABRT` 强退，跳过协议关闭帧与 `cleanup_session_install()`。
- **修复方案**：stderr 日志改用 `let _ = writeln!(io::stderr(), ...)` 吞掉写错；`spawn()` 与时间戳转换全部返回 `Result` 优雅降级。

#### [P2-18] `helper/build.ps1` 的静态 ELF64 校验存在多处截断与漏检

- **位置**：`helper/build.ps1:55-77`（`Assert-HelperStaticElf`）
- **根因**：读取 64 位 `e_phoff` 使用了 `ToUInt32`（而非 `ToUInt64`）；未校验 `phnum > 0` 且未处理扩展节数 `PN_XNUM`（`0xffff`）；PowerShell 中 `[uint64]` 加法溢出时静默升级为 `double` 失去精度；且未确认至少存在可加载的 `PT_LOAD` 段。
- **修复方案**：改用 `ToUInt64` 并做边界/溢出显式检查，拒绝 `phnum == 0` 或 `0xffff`，并断言存在 `PT_LOAD` 且不存在 `PT_INTERP` / `PT_DYNAMIC`。

---

### 3.4 P3 级问题（低危瑕疵、细节一致性与死代码）

| 编号 | 位置 | 问题描述 | 建议修复 |
|---|---|---|---|
| P3-1 | `internal/ui/connections.go:552` | `formFooter` 边框写反为 `s.BorderWidth(0, 1, 0, 0)`（画成右侧竖线而非顶部分隔线） | 改为 `s.BorderWidth(1, 0, 0, 0)` |
| P3-2 | `internal/ui/settings.go:272` | 空连接提示文案仍称“请先通过顶部‘连接’创建”，而连接按钮已迁至左侧栏底部 | 更新文案指向左侧栏底部“连接” |
| P3-3 | `internal/ui/shell_status.go:46-102, 203` | `total <= 0` 导致 0 字节文件显示“0 B / 未知大小”；上传卡片未展示 `Index/Count` 批次序号 | 改为 `unknown \|\| total < 0`，多文件上传显示 `Index/Count` |
| P3-4 | `internal/app/dragout.go:388-394` | `stagedLocalName` 提取 `stem` 后未去尾部空格，漏拦 `"CON .txt"` 类 Windows 保留设备名 | 查表前加 `stem = strings.TrimRight(stem, " ")` |
| P3-5 | `internal/preview/classify.go:220` | `extOf` 按 `/\` 切分，误伤合法包含 `\` 的 Linux 文件名（如 `foo\.exe` 绕过已知二进制表） | POSIX 远程文件名仅按 `/` 切分 |
| P3-6 | `internal/stream/stream.go:216, 306` | 先做非恒定时间 `map` 查找再调 `subtle.ConstantTimeCompare`，注释宣称的常量时间比较无效 | 修正注释说明依赖 192-bit 熵与 `127.0.0.1` 回环边界，避免误导 |
| P3-7 | `main.go:80-95` | `app.log` 无大小上限/轮转会长期无限增长；`PathLogs` 失败直接 `log.Fatalf`（Windows GUI 下静默闪退），与下方 `OpenFile` 降级策略矛盾 | `PathLogs` 失败同样降级到无文件日志；引入简单单文件滚动/截断上限（如 5 MiB） |
| P3-8 | `internal/thumbhelper/protocol.go:537` | 注释写 `68-byte`，实际编码与协议文档均为 `72` 字节 | 更正注释为 `72-byte` |
| P3-9 | `internal/ui/preview_video.go:130, 145` | `ctx.After` 返回的取消函数被丢弃，反复拖动或切换视频时旧定时器未主动取消 | 保存并替换取消旧 timer，在 `OnCleanup` 清理 |
| P3-10 | `internal/app/app.go:361`、`preview.go:75`、`config/store.go:114` | 启动时悬空 `LastConnectionID` 未像 `DefaultConnectionID` 用 `profileByID` 清理；`Viewer.gen` 死字段；`writeFileAtomic` 未复用包内测试钩子 `renameFile` | 统一清理逻辑、移除死字段、复用 `renameFile` |
| P3-11 | `internal/ui/windows.go:336, 418`、`settings.go:173`、`icons.go:123-134` | 3 处全仓零引用死函数（`focusBrowserWindow`、`closeAllViewerWindows`、`settingsUI.disable`）；图标表缺少 `.m2ts/.mdown/.mkd/.mkdn/.pl/.pm/.awk/.bat/.cmd/.psm1/.psd1` | 清理死代码，同步补齐图标扩展名映射 |
| P3-12 | `helper/src/source.rs:51-61, 172-200, 325-345` | `is_root_user()` 仅检 `geteuid()==0` 未检 `getuid()==0`；`open` 缺 `O_NOCTTY` 与 `EINTR` 重试；`fstat_fd` 未显式校验 `S_IFREG`；L335-342 存在完全相同的重复 `if/else` 死分支；2262 年后 `i64` 纳秒饱和 | 补齐 `getuid()==0`、`O_NOCTTY`/`EINTR` 与 `S_IFREG` 校验，删除重复分支 |
| P3-13 | `helper/src/cache.rs:414-417, 738-769, 1458-1466, 1534, 1691-1718` | `store`/`lookup` 更新访问时间额外 reopen 而未直接对已有 fd 调 `futimens`；`clear()` 部分删除失败时仍把内存统计归零；`invalidate()` 未调 `verify_live()`；负时间戳 `stat_mtime` 纳秒方向反向 | 直接复用 fd 调 `futimens`，`clear()` 仅移除实际删除项，补齐 `verify_live()` 与负时间戳处理 |
| P3-14 | `helper/scripts/rust-env.ps1:20-74`、`helper/test.ps1:21`、`helper/build.ps1:149-169`、`helper/src/engine.rs:471` | 预置 `RUSTUP_TOOLCHAIN` 绕过 `-RequireMuslTargets` 校验；`test.ps1` 缺 `--locked`；`build.ps1` 手工拼接 JSON；`Hello.max_side` 经校验存储但在 `engine.rs` 从未实际使用 | 修复目标校验、加 `--locked`、用 `ConvertTo-Json` 输出 manifest、生效或约束 `Hello.max_side` |

---

## 4. 工程体系、架构与可维护性审核

### 4.1 值得保持的工程实践

1. **严格的层次隔离与接口克制**：不造泛化的事件总线或抽象框架，边界精确落在 4 个真实隔离面（远程 SFTP、预览分类解码、本地回环流服务、可选 helper 伴随通道）。
2. **明确的取消与内存预算模型**：预览并发 2 槽 + `previewGate` / `previewEpoch`、4 MiB 分块读图、4096 显示降采样、8 KiB 文本先嗅探后分配、16 MiB 全局视频预读预算与下载 2×512 KiB 流水线均有清晰的契约文档与基准数据支撑。
3. **高密度的无外部依赖自动化测试**：单测覆盖连接、多窗多标签、拖拽、权限、异常 EOF、UI 几何与渲染像素，整体运行仅 ~11 秒。

### 4.2 工程与代码结构短板

1. **缺失 CI 流水线（最紧迫的工程缺口）**
   - 仓库没有任何自动化工作流（如 GitHub Actions）。
   - **直接后果**：① Windows 下无法跑 Linux `#[cfg(unix)]` Rust 测试与 `TestEmbeddedHelperLinux`，导致 **P0-1** 如此严重的实机必现缺陷直接合入；② 无 CGO 环境长期未跑 `go test -race ./...`，导致 **P0-3 / P0-4** 竞态漏网。
   - **建议**：建立双矩阵 CI：
     - `ubuntu-latest`：运行 `cargo test --offline --locked`、`go test -race -count=1 ./internal/thumbhelper ./internal/remote/... ./internal/stream ./internal/preview ./internal/config`（含真实 `TestEmbeddedHelperLinux`）。
     - `windows-latest`（带 mingw-w64/gcc）：运行 `go test -race -count=1 ./...`、`go vet ./...`、`go tool mygo vet ./...` 及 `.\build.ps1 -SkipInstaller`。

2. **连接生命周期清理存在 5 处重复状态机漂移**
   - `beginConnect`、`failConnect`、`Disconnect`、`handleTransportError`、`Shutdown` 各自维护了一套近乎相同但顺序和条目略有差异的清理序列（例如 `beginConnect` 先 `closeSession` 后 `stopActiveWork`，而 `Disconnect` 相反；`Shutdown` 漏清上传队列；`stopActiveWork` 漏清 `dragStage`）。
   - **建议**：收敛为统一的内部方法 `teardownSession(opts)`，集中管控所有资源释放顺序与不变量。

3. **`App` 上帝对象与高复杂度长函数**
   - `App` 结构体（`internal/app/app.go:210-331`）聚合了 70+ 字段，涵盖连接、多窗标签、旧单标签兼容层、预览池、查看窗、下载、上传、拖出暂存、缩略图调度/LRU 与 Quick Access；`beginDownloadEntry`（314 行）、`SubmitConnection`（165 行）、`runUploadBatch`（149 行）、`helper/src/cache.rs`（2,345 行）体量偏大。
   - **建议**：在保持 `internal/app` 对外 API 不变的前提下，将下载管道、上传执行器、缩略图管理器拆为包内独立子结构体；将 `helper/src/cache.rs` 拆分为 `format.rs`、`backend_unix.rs`、`backend_win.rs`、`store.rs`。

4. **UI 主线程同步阻塞 I/O 与高频重复计算**
   - `SubmitConnection` / `AutoConnectDefault` 在 UI 线程同步 `os.Stat` + `os.Open(KeyPath)`（若路径指向脱机 UNC 共享，主线程冻结 20–45 秒）。
   - `beginDownloadEntry`（`os.OpenFile`）、`EnsureDragOut`（`os.MkdirTemp`）、`SaveTableLayout` / `PinQuickAccess`（`config.Save` 含 `fsync`）、`settingsUI.defaultInfo`（响应式回调中频繁调用 `HasSavedSecret` 读 Windows Credential Manager）均在主线程同步执行。
   - `shell.go:119-138` 将左侧栏 `shellSidebar` 和底部 `shellStatusBar` 放在 `DynamicOn(win.ActiveTab)` 内部，每次切标签销毁重建侧栏导致滚动位置丢失；`shell_filegrid.go` 与 `shell_filelist.go` 重复维护排序 Memo 与拖出手柄包装；多窗口场景下每个窗口各自 `Watch` `TableLayout` 重复序列化 JSON。

5. **构建脚本与仓库卫生**
   - `build.ps1:96-115`（`Reset-BuildOutputIntegrity`）会在工作区父目录创建 `.lfl-build-stage-<guid>` 临时目录，越出项目目录边界；`build.ps1:34-50` 每次构建全量读入 `helper/vendor/` 并在工作区原地改写文件，可能造成意外脏工作区。
   - `internal/thumbhelper/assets/lfl-thumb-helper-linux-*`（约 2.17 MB）直接提交在 Git 仓库中且 `.gitattributes` 未显式声明 `binary`；源码文件 CRLF/LF 混用（`theme.go`、`connections.go`、`shell_menu.go`、`shell_status.go`、`preview_root.go` 等为 CRLF，其余多为 LF），建议在 `.gitattributes` 统一 `* text=auto eol=lf`（保留 `.cmd` 为 CRLF、二进制为 `binary`）。
   - `mygo.json` 含无用的 `ios` / `android` 字段（项目明确只做 Windows x64）。
   - `helper/build.ps1` 存在默认无 `CARGO_HOME` 崩溃、空格路径 `RUSTFLAGS` 缺陷（P1-18）以及 ELF64 校验截断/漏检（P2-18）。

---

## 5. 分阶段修复落地建议

### 第一阶段：止血修复（P0 + 高危安全与核心功能 P1）

1. **Rust Helper Linux 实机与解码安全止血**：
   - 修复 `cache.rs` `list_cache_names` 独立 `openat(".")`（P0-1）与 `linux_integration_test.go:108` 断言；
   - 移除 WebP `decoder.orientation()` 消除 ~60 B WebP 4 GiB OOM DoS（P0-2），同步配置 GIF/PNG 严格 `Limits`、先缩放再旋转与单缓冲所有权转移（P1-16）；
   - 修复 `flush_outputs()` 按剩余信用裁切分片（P1-17）、修复 `helper/build.ps1` `CARGO_HOME` 与 `CARGO_ENCODED_RUSTFLAGS`（P1-18），确保非 0 退出自清理（P2-2）后重新编译签发 `internal/thumbhelper/assets/`。
2. **Go 并发与配置止血**：修复 `RefreshThumbnailCache` / `ClearThumbnailCache` 捕获 `a.connCtx`（P0-3）、修复 `startThumbnailHelper` `WaitGroup.Add` 竞态（P0-4）、删除 `initThumbnails` 对 `a.thumbSettings` 的清零覆盖（P1-1）。
3. **安全与数据完整性加固**：
   - 修复 `fileWriter.Close()` 吞断线错误与错误分类（P1-5）；
   - 修复 `uploadOneFile` 优先 `PosixRename` 原子替换与目录覆盖处理（P1-6）；
   - 修复 `SubmitConnection` 改主机复用旧密码与 helper 授权（P1-7）；
   - 修复 `dragStage` 跨连接隔离、`IsStagedDragPath` 大小写/短路径与 `StartUploadDrop` 兜底（P1-8、P1-9）；
   - 修复 Windows NTFS Junction 与 `validUploadName` 反斜杠拦截、远端 `Lstat` 预检（P1-10、P1-11）；
   - 修复下载保存框回调 `gen` 校验（P1-13）。
4. **明显 UI 失效修复**：修复侧栏已保存连接点击打开（P1-2）、修复 `tokenizeBatch` 漏发 `TokenText`（P1-3）、补齐 4 个导航快捷键（P1-15）、修复多窗指纹确认框隔离（P1-14）。

### 第二阶段：协议稳定性、性能与交互打磨（剩余 P1 + P2）

1. 重构 `thumbhelper/client.go` `readLoop` 的 per-call 取消信号与异步 credit 回写（P1-4）；修复 `retireThumbJob` 并发槽释放与 `StatusBusy` 误拉黑（P1-12）；修复 `embeddedSession.Close()` 先清理再关 SSH（P2-2）与 `WorkerPool::shutdown()` 不可中断阻塞（P2-4）。
2. 修复 `stream/prefetch.go` `windowEnd` 区间匹配（P2-1）；优化 Rust `cache.rs` 避免每次 `store()` 全量 `reconcile` 与 `openat` 风暴（P2-3），修复 `openat` 瞬态错误误删、`mkdirat/setgid` 竞态、`cache_ttl_secs==0` 抖动与 8192 截断（P2-15、P2-16），消除 `panic="abort"` 非致命崩溃路径（P2-17）与 ELF64 校验缺口（P2-18）。
3. 为 Go 主图片预览补齐 JPEG EXIF Orientation（P2-5），查看窗 `Retry()` 刷新文件 `Stat` 尺寸（P2-6）。
4. 集中清理 UI 交互与边界问题：自拖出不触发上传遮罩、`emptyDrag` 去共享状态、`SM_SWAPBUTTON`、视频全屏绑定所属窗、地址栏内边距点击、副屏负坐标定位、设置页细粒度绑定（P2-13、P2-14）。

### 第三阶段：工程与 CI 建设（P3 + 架构演进）

1. 引入双平台（Linux + Windows）CI：强制跑通 `go test -race ./...`、`cargo test --offline --locked` 与 `TestEmbeddedHelperLinux`。
2. 抽取 `App.teardownSession` 消除 5 处清理漂移，逐步拆分 `App` 上帝对象与 `cache.rs`，将同步磁盘/凭据 I/O 移出 UI 主线程。
3. 清理全部 P3 瑕疵（P3-1 至 P3-14）、死代码、日志轮转与 `.gitattributes` 行尾统一。

---

## 6. 修复落地记录（2026-12-22）

本节记录本次按报告完成修复后的状态；上述 1–5 节保留原始审核基线与发现，不随实现回写。

### 6.1 缺陷条目

- **P0（4/4 已修复并加回归）**：P0-1 Linux 目录枚举改用独立 `openat(".")` 并检查 `readdir` 错误，`linux_integration_test` 修正格式断言并补不透明/透明 PNG 断言；P0-2 仅从 JPEG APP1 解析方向，WebP 不再走 `orientation()` 元数据读取；P0-3 缓存刷新/清空在 UI 线程捕获 `connCtx`；P0-4 helper 启动返回与 Shutdown 通过原子所有权交接，禁止回调内 `WaitGroup.Add`，迟到会话被精确关闭。
- **P1（18/18 已修复并加回归）**：缩略图配置保留（P1-1）；侧栏已保存连接草稿入口（P1-2）；批处理逐字节 token 与命令首词 REM 识别（P1-3）；客户端 per-call 完成信号与异步信用写入（P1-4）；`fileWriter.Close` 真实等待/错误分类（P1-5）；覆盖上传优先 `Replace` 原子替换、无 `posix-rename` 时隐藏备份恢复，文件覆盖远端目录统一拒绝（P1-6）；改目标不复用旧密码/helper 授权（P1-7）；拖出按连接代次隔离、克隆切片、回调代次校验（P1-8）；暂存路径绝对化/短路径展开/Windows 大小写折叠并在 App 入口过滤（P1-9）；Junction/`ModeIrregular` 跳过与反斜杠名称拒绝（P1-10）；`UploadFS.Lstat` 不跟随链接、重复相对路径拒绝、未确认覆盖用 `RenameNoReplace`（P1-11）；缩略图槽保留到实际调用返回且 Busy/Canceled 可重试（P1-12）；保存框捕获 `SessionGen` 并单飞（P1-13）；指纹请求按 `WindowID` 归属发起窗（P1-14）；注册 `Alt+←/→/↑` 与 `F5`（P1-15）；Rust 解码严格 Limits、PNG 辅助块忽略、GIF 首帧预检、单缓冲所有权、先缩放后方向（P1-16）；`flush_outputs` 按剩余信用裁切分片（P1-17）；helper 构建脚本 `CARGO_HOME`/`CARGO_ENCODED_RUSTFLAGS`（P1-18）。
- **P2（18/18 已修复并加回归）**：预读 `windowEnd` 匹配 span 区间尾块（P2-1）；helper 关闭先杀进程并经仍存活的 SFTP 清理，Rust 非参数错误退出自清理（P2-2）；store 不再全量 reconcile，跨进程维护低频化与 `fstatat`（P2-3）；WorkerPool 有限等待与 `CheckedReader` 可中断解码（P2-4）；主预览 JPEG EXIF 1..8（P2-5）；Retry 后台刷新文件大小（P2-6）；迟到连接立即关闭、非 Shutdown 异步关会话并纳入 WaitGroup、下载子读取等待收敛（P2-7）；私钥有界读取并清零、`List` 过滤异常名、应用层 keepalive（P2-8）；超长缩略图路径返回单请求 `invalid_request`、握手失败有界等待（P2-9）；缩略图 nil 防御、解码 recover/格式/尺寸校验与缓存字节扣减（P2-10）；Shutdown 提前关 stream、清上传状态、dragStager closed、关窗拒绝 UploadPrompt（P2-11）；文本截断仅实际读满、readAtFull 边界与 ImageMaxBytes 兜底、关闭标签/路径 NUL/回调 closed/共享 probe 取消顺序修复（P2-12）；拒绝自身拖出遮罩、seq 绑定 Done、`SM_SWAPBUTTON`（P2-13）；全屏所属窗、密钥选择防重入/代次、地址栏点击分支、副屏负坐标、原生窗口锁外调用/销毁检查/关闭顺序、设置细粒度绑定（P2-14）；缓存瞬态错误不删有效项、EINTR 重试、setgid 兼容与 mkdir 竞态（P2-15）；`cache_ttl_secs==0` 完全禁用持久缓存、移除 8192 启动截断（P2-16）；stderr 日志吞错、线程 spawn/时间戳失败降级（P2-17）；ELF64 校验改用 64 位、溢出边界、PT_LOAD/PT_INTERP/PT_DYNAMIC 检查（P2-18）。
- **P3（14/14 已修复）**：P3-1 表单 footer 顶部边框；P3-2 设置提示指向左侧栏底部；P3-3 0 字节/未知大小与上传批次序号；P3-4 `CON .txt` 保留名；P3-5 POSIX 扩展名切分；P3-6 恒定时间注释澄清；P3-7 PathLogs 降级与 5 MiB 单文件轮转；P3-8 72-byte 注释；P3-9 视频计时器取消；P3-10 悬空 last/default 连接 ID 清理、删除 `Viewer.gen`、config 原子写复用 `renameFile`；P3-11 UI 死代码与图标扩展映射；P3-12 source 双重 root 拒绝/O_NOCTTY/EINTR/S_IFREG/死分支/饱和；P3-13 缓存 `futimens`/部分清空统计/verify_live/负时间戳；P3-14 工具链预置校验/`--locked`/`ConvertTo-Json` 清单/`Hello.max_side` 约束。

### 6.2 工程体系与验证

- 新增 `.github/workflows/ci.yml`：Ubuntu 运行 Rust unix 路径测试、Go `-race` 核心包与 Linux 嵌入 helper 集成；Windows 安装 MinGW GCC 运行全量 Go `-race`、`go vet`、`go tool mygo vet`、helper 测试和 `.\build.ps1 -SkipInstaller`。
- `build.ps1`：默认在 `.gotmp` 内暂存低完整性输出；Low-integrity 沙箱下仅在 `.gotmp` 同样为 Low 时回退到工作区父目录同卷私有 staging 并在 finally 清理（普通构建不越出仓库）。vendor CRLF 归一先备份到 `.gotmp`，在 finally 还原，不污染工作树；.NET Framework/PowerShell 5.1 兼容。
- `.gitattributes` 统一文本 LF、`.cmd/.bat` CRLF、二进制不转换、vendor 原字节保持；`mygo.json` 移除移动端字段；`AGENTS.md`、`docs/THUMBNAIL_HELPER_PROTOCOL.md`、`helper/README.md` 同步新不变量与语义。
- `cache.rs` 已拆分为 `format/backend_unix/backend_win/store/tests/extra_tests`；App 以 `sessionRuntime/downloadRuntime/thumbnailRuntime/dragRuntime/uploadRuntime/windowRuntime/previewRuntime` 子结构体组合状态，抽取统一 `teardownSession`；UI 侧栏移出活动标签动态子树。下载/上传/缩略图/预览的同步 API 校验契约保持不变，未做破坏性异步 API 重写。
- 验证证据见 `AGENTS.md`「测试与验证现状」：本机 Windows x64 已通过全量 Go 测试、`go vet`、`go tool mygo vet`、`go build`、Rust 57 项测试/双 musl target 类型检查、离线统一构建及 vendor CRLF 还原探针；本机无 C 编译器与 Linux 发行版，`-race` 与 Linux 实机运行留给 CI/目标主机，未宣称本地实机验证。

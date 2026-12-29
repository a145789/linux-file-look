# AGENTS.md — Linux File Look 开发指南

仓库内 AI / 开发者的唯一工程约定。`README.md` 只给最终用户看；不要恢复 `BUILD_SPEC.md`。

## 项目定位与明确不做

Windows x64 原生桌面工具（MyGo 原生 UI，无 WebView，MIT 开源协议，见 `LICENSE`），经 SSH/SFTP 浏览 Linux 文件：

- 唯一活动连接；多同级浏览窗 / 标签共享连接（无主窗），支持标签重排、拖出独立窗、新窗打开、Quick Access、单文件与多选批量下载、复制路径、通知 / 横幅。
- 普通浏览只读；仅 3 处受限远端写 / 执行例外：① 拖入上传（唯一主连接写路径）；② 显式右键交互式 Shell；③ 按连接显式启用的可选缩略图 helper。
- 双视图（每标签独立，不落盘）：列表（`Table`）与大图标（虚拟化 `GridView`），共享选区 / 排序，切换不重列目录。
- 设置在左侧栏底部（与“连接/断开”“管理连接…”并列）：默认连接 + 可选 helper + 应用更新（签名校验、静默后台更新、预发布开关、异常启动自动回滚）。

**明确不做**：除拖入上传外的远程写（删 / 重命名 / 编辑保存 / 新建）；任意远程命令 / 脚本接口；额外视图档位、自定义缩略图尺寸、视频缩略图、文件夹拼图；远端全局 / 递归搜索、多连接并发、分栏、文件夹下载、断点续传；PDF / Office / 压缩包 / 十六进制预览；插件、本机持久缩略图缓存、多语言、自定义主题、托盘 / 开机启动 / 系统右键集成、SSH config / agent / ProxyJump / 端口转发 / 键盘交互认证、非 Windows x64。

## 工具链与常用命令

- Go `1.27.3+`（module `linux-file-look`）；**MyGo 锁定 `v1.0.0-beta.18`**（严禁擅自升级 / `go get -u`）；其他依赖仅 `x/crypto/ssh`、`pkg/sftp`、`x/image`。
- Rust helper（`helper/`，无 MyGo / FFI）：锁定 `1.98.1` + `Cargo.lock` + 离线 vendor（`x86_64/aarch64-unknown-linux-musl`），构建临时归一 vendor LF 后还原，不联网。
- 改 MyGo 前读 `go tool mygo skills`、`go tool mygo skills get maintenance`；不改 MyGo 源码。

```powershell
.\build.ps1                            # 全量离线构建：Rust 双架构 → manifest.json → exe + 安装包（支持 -SkipInstaller / -SkipHelper / -SkipVendorNormalize / -Version / -PortableZip；$env:CI 下复用宿主 GOCACHE/LOCALAPPDATA）
.\build.cmd                            # 同上（缓存/临时目录默认在 .gocache / .gotmp）
$env:GOTOOLCHAIN='go1.27.3'; $env:GOPROXY='https://goproxy.cn,direct'; $env:GOSUMDB='sum.golang.google.cn'
go test -count=1 ./... -timeout 240s   # 全量测试
go vet ./...
go tool mygo vet ./...                 # 必须零告警
go build ./...
go tool mygo dev
go tool mygo build .                   # 仅 Go/MyGo → build/windows-amd64/（先退出运行中的 exe）
pwsh ./helper/test.ps1                 # cargo test --offline --locked
pwsh ./helper/build.ps1                # 仅构建 helper 与 manifest
```

- `automation_e2e.go` 仅 `-tags e2e` 编译；本地只读夹具 `tools/testsftp`（`127.0.0.1:18022`，见其 `README.md`）。
- CI（`.github/workflows/ci.yml`）：推送 `main` / PR / 手动触发；`linux`、`windows-test`、`windows-build` 三路并行（接入 `Swatinem/rust-cache@v2`、`actions/cache@v6` 缓存 MyGo 原生库、`setup-go` 缓存与 Defender 排除）。`linux` 跑 Rust 与纯 Go 包 `-race`（含 `TestEmbeddedHelperLinux`）；`windows-test` 优先复用预装 MinGW GCC（未命中走带缓存 `setup-msys2`）跑 Windows/UI/app 包 `-race` 及剩余包非 race 测试；`windows-build` 跑 `vet` / `mygo vet` 与 `-SkipInstaller` 构建并上传 7 天快照产物，未改 `helper/**` 时跳过 Rust 工具链/测试/重编（CI 重编时用 `thin` LTO + `codegen-units=4`）。
- Release（`.github/workflows/release.yml`）：推送 `v*.*.*` 标签或手动触发；`verify-linux` 与 `build-windows` 并行执行（Windows 校验版本号与 `CHANGELOG.md`、跑全量 `-race` / `vet` / `mygo vet`、用 `MYGO_UPDATER_PRIVATE_KEY` 进行完整 LTO 签名构建 NSIS 安装包 + 便携 ZIP + `install.ps1` + delta + `update-windows-amd64.json` + `SHA256SUMS` 并执行 `verify-release-assets.ps1` 后暂存产物），两者均通过后由独立 `publish-release`（Ubuntu，仅其持有 `contents: write`）创建草稿、先传 payload、**最后上传 `update-windows-amd64.json`** 后发布。
- 本机无 C 编译器 / Linux 时须如实说明未本地跑 `-race` 与 Linux 实机测试。

## 代码地图与依赖边界

```text
main.go                  入口、MyGo 生命周期、app.log（5 MiB 轮转 + asyncLogWriter 异步有界写盘）、mygoSecrets / sftpConnector / mygoUpdater
internal/buildinfo/      编译期 Commit/BuildDate 注入与 GitHub 仓库/发行版/变更日志常量
internal/config/         Config、Normalize/Validate、default_connection_id、quick_access、updates、原子写/损坏备份
internal/remote/         Entry、只读 FS/Reader、可选 UploadFS/Writer 与 ShellFS/ShellConn、ErrorKind 映射
internal/remote/sftpfs/  认证、known_hosts、取消隔离 Client/fileReader、keepalive；upload.go（并发写）、shell.go、metrics.go（250 ms 慢操作限流日志 / LFL_SFTP_TRACE）
internal/preview/        扩展名分类（含 .ts）、嗅探、ReadText 单缓冲、图片上限/EXIF/DownscaleImage
internal/stream/         127.0.0.1:0 回环 Range 服务、多 token 撤销；prefetch.go 有界预读、cache.go（音视频共用短期块缓存）
internal/thumbhelper/    内嵌 Rust 二进制与 SHA-256 清单、协议 v1、信用流控、钉定公钥伴随 SSH 部署/清理
helper/                  独立 Rust Linux helper：协议、安全打开/源身份校验、解码、私有缓存 cache/
internal/app/            App 状态机（session/dircache/download/thumbnail/drag/upload/shell/window/preview/updater，UI 独占）
internal/ui/             MyGo 视图：主窗/标签(tab_menu.go)、列表/网格(shell_filelist/filegrid.go)、
                         drag/upload/settings(settings_updates.go)/connectionUI、preview_*（含 audio_player*.go / preview_audio.go）、shell_terminal.go、theme/icons
scripts/                 发版控制（release.ps1）、变更日志提取（extract-changelog.ps1）、发行资产校验（verify-release-assets.ps1）
tools/testsftp/          只读 SFTP 验收夹具
```

- 单向依赖：`config / remote / remote/sftpfs / preview / stream` 不导入 MyGo UI；`ui` 不直接调 SFTP；`thumbhelper` 不导入 `app / ui`（经 `Provider/Session` 接口交互）。
- `internal/ui/shell_terminal.go` 是唯一导入 MyGo `plugins/terminal`（libghostty-vt）的产品代码；`app` 只持有 `remote.ShellConn`。
- 仅保留 5 个真实边界（远程数据源、预览、视频流、可选 helper、终端插件），不造框架 / 事件总线 / 插件系统。
- `docs/THUMBNAIL_HELPER_PROTOCOL.md` 为协议契约；`docs/{CODE_AUDIT_REPORT,MEMORY_OPTIMIZATION_REPORT,SFTP_PREFETCH_BENCHMARK}.md`、`CODE_REUSE_REPORT.md` 仅为历史报告。

## 硬性不变量

### 只读与三个受限例外

- **主浏览层只读**：`remote.FS` 仅 `RealPath / List / Stat / Open / Close`；远程路径一律 POSIX `path`（禁 `filepath`）；浏览 / 预览 / 下载 / 拖出 / 缩略图主路径不调写 API 或 `ShellFS`，不拼 shell。
- **拖入上传**（`internal/app/upload.go`、`internal/remote/sftpfs/upload.go`）：仅拖入已连接且 `NavReady` 的活动标签时触发；过滤 `IsStagedDragPath` 并去重；仅收普通文件与目录（跳过符号链接 / Junction 等并计数，拒非法 basename）。先写 `.lfl-upload-<16hex>.part` 并 `Close` 成功后安装（新文件 `RenameNoReplace`；确认覆盖非目录优先 `Replace`/`posix-rename`，仅 `ErrReplaceUnsupported` 时备份回退）。远端一律 `Lstat` 不跟随符号链接；拒文件覆盖同名目录（含空目录）；冲突须先经发起窗 `UploadPrompt` 确认，未确认不动目标。取消 / 失败用 5 s 独立上下文尽力删临时文件，不损原目标；串行 FIFO 排队；成功后刷新显示目标目录的就绪标签并保留选区。
- **交互式 Shell**（`sftpfs/shell.go`、`app/shell.go`、`ui/shell_terminal.go`）：仅目录或空白处右键触发（普通文件无此项）。复用已校验主 SSH Client 开独立 PTY channel（`xterm-256color`, 24×80）；固定 `exec /bin/sh -c` 执行单引号转义的 `cd -- <abs> && exec "${SHELL:-/bin/sh}" -l`（无 NUL 绝对路径，禁插值），缩放走 `WindowChange`。无任意命令 API；关窗只关该 channel，`teardownSession` 统一关闭全部 Shell。
- **可选缩略图 helper**（`thumbhelper`、`helper/`）：默认关闭、按连接显式同意后启用；客户端与 `geteuid()==0` 双重拒 `root`。启动后主动降低自身 CPU/IO 优先级，并在 ≤2 核服务器上限制缩略图 worker 并发。伴随 SSH 钉定主连接 `ServerKey()`；向新建 `0700` 私有会话目录 `O_EXCL` 上传内嵌二进制并回读校验 SHA-256，固定 `--stdio` 执行（架构探测仅 `/bin/uname -m` 或 `/usr/bin/uname -m`）。不装服务、不监听、不 fork 其他程序、不联网、不改用户文件；停用 / 断线 / 退出精确清理本次会话目录。
  - 协议 v1（`docs/THUMBNAIL_HELPER_PROTOCOL.md`）：帧 ≤65536 B、信用流控（≤2 MiB）、`O_NOFOLLOW|O_CLOEXEC` 并核对 `dev/ino/size/mtime_ns/ctime_ns`；异常只关伴随会话并退回原图标，不影响主 SFTP，重连最多自动重试一次。
  - 协商扩展（`HelloAck.capabilities`）：`ImagePreview`（bit 4，帧 15/16）复用安全解码/EXIF/透明 PNG 管线，但使用独立 64 MiB / 16384 px / 1 亿像素 / 12 s 预算，`max_side ≤4096`，回传输出尺寸与方向校正后的原始宽高，不读写持久缩略图缓存。仅向当前查看窗提供降采样图；损坏/超限直接提示且不二次拉原图，超时/I/O 或伴随故障只关 helper 并退回纯 SFTP。设置同意文案必须随能力与 build_id 同步更新。
  - `ProbeRead`（bit 5，帧 17/18）：同一次只读打开内先读前 8 KiB 按 NUL / 非法 UTF-8 >10% 判定二进制；二进制只回 `is_binary`、真实大小和嗅探字节数，零正文传输；文本最多读 256 KiB，仅 `file_size >256 KiB` 且读满才标截断。正文可选纯 Rust LZ4 block 压缩，Go 端按 `raw_len` 与 256 KiB 硬上限有界解压并沿用 UTF-8 修复；空文件、`.ts` 转视频、预检合并及失败回退纯 SFTP 语义不变。
  - `StreamRead`（bit 6，帧 19–21）：每流独立 `StreamCredit`（单流上限 8 MiB，客户端最多 2 条并发流、各 4 MiB 窗口，消费完整原始帧后才补充），helper 读前预留信用且每流待发事件 ≤128 KiB，保证大流不阻塞 `Ping`/缩略图/预检/目录/媒体头。60 KiB 顺序块、整文件流自适应 LZ4（收益不超 10% 即永久透传）、视频 Range 不压缩且不缓冲整文件；EOF 帧附请求区间原始字节的 SHA-256。下载与拖出在 `.part` 写入端再算一次摘要并校验字节数后才原子改名；伴随失败只关 helper，下载/拖出清理 `.part`，视频 Range 回退主 SFTP 独立句柄。主 SFTP 只读边界不变。
  - `ListDir`（bit 7，帧 22/23）：`O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC` 持有单一目录句柄，Linux 用 `fstatat(dirfd, AT_SYMLINK_NOFOLLOW)`，128 项/批流式回传名称/类型/大小/mtime/权限，过滤规则与 `sftpfs.List` 对齐。`Cancel` 在每次 `readdir` 前与逐项检查并立即关闭 DIR*；客户端重建并排序 `remote.Entry`，失败退回 `sftpfs.List`，保留 `FilterHidden` / 选区 / 切换取消规则。
  - `VideoProbe`（bit 8，帧 24/25）：纯 Rust 仅解析容器头，不引入 ffmpeg 或解码帧。MP4/MOV 最多扫描 512 个顶层 box、仅读取 ≤2 MiB 的 `moov` 并在其中跟随 `trak/mdia/stbl/stsd` 提取首个音视频编码；MKV/WebM 最多读取头 256 KiB 解析 EBML `DocType`/Tracks。返回容器/编码标签、兼容性风险与 `moov_offset/length`；探针异步运行，风险提示走独立 `Viewer.VideoHint` 信号以免重建播放器。尾部且 ≤2 MiB 的 `moov` 通过 `StreamRead` 做摘要校验后预热到 4 项 / 8 MiB 内存表，`helperRangeReader` 优先本地服务该范围，失败回退主 SFTP/不阻塞播放。
  - 服务端私有缓存：`${XDG_CACHE_HOME:-$HOME/.cache}/linux-file-look/thumbs/v1/`（目录 `0700`、文件 `0600`），`*at` 不跟随符号链接、独立 `openat(".")` 枚举、头含摘要 / CRC、原子改名；默认 256 MiB / TTL 30d / LRU；`cache_ttl_secs==0` 禁用落盘；瞬态错误不删有效项；清空只删自有项。
  - 客户端缩略图：仅请求可见普通图片（最大边 96–128 px，列表 22 DIP / 网格 124 DIP `Contain`，透明保 alpha），并发 ≤2，`Busy/Canceled` 不写永久失败表；内存 LRU 192 项 / 8 MiB，无本地持久缓存；失败退回原图标。

### 认证、密钥与数据安全

- 严格自有 `known_hosts`：首次未知经 `HostKeyRequest.WindowID` 发起窗确认；不一致 / 吊销直拒；严禁 `InsecureIgnoreHostKey`。
- 秘密（密码 / 口令 / 私钥）只走 `mygo.Secrets`（`conn/<id>/password`、`conn/<id>/key_passphrase`），绝不进 `config.json` / 日志 / 错误 / URL；私钥读取 ≤1 MiB 并清零。
- `default_connection_id` 自动连接每进程最多一次，仅用已保存凭据、不绕主机密钥校验，缺凭据只显横幅；删默认连接同次保存清空。
- 路径全走 `mygo.App.Path`；损坏配置备份 `config.json.corrupt-*` 降级启动并通知；日志不记秘密、token URL、文件内容或 Shell I/O。

### 生命周期、并发与取消

- 信号 / 元素仅主线程读写；后台经 `Post` / `App.dispatch` 回主线程并校验 `!closed && gen == App.gen && req/seq && Phase == Connected`。
- **取消隔离（`sftpfs`）**：单操作取消绝不关共享 SSH/SFTP Client；阻塞调用放 worker，取消即返 `KindCanceled` 并异步关迟到 `Open`。
- **EOF 语义**：仅**裸 `io.EOF`** 视为正常结尾；包装过的 `io.EOF` 必须原样传播。
- **统一收口**：`teardownSession(shutdown)` 按序作废预览、取消 `connCtx`、停任务 / 上传 / 下载 / 查看窗 / Shell / helper 再关会话。无主窗：失最后标签即关空窗（不补），最后目录窗关闭触发幂等 `Shutdown()`。
- **预览预算与 gate/epoch**：`previewSlots` 固定 `2`（勿降为 1）。批量取消须**先**原子失效 `previewGate` / 递增 `previewEpoch`，**再**取消 ctx；`acquirePreviewSlot` 取槽后在 `fs.Open` 前复核保证零漏跑 I/O。

### 传输、拖拽、预览与视图

- **音视频流**（`stream`）：`127.0.0.1:0`、每查看窗 32 字符 `crypto/rand` token（`/v/<token>`）、仅 GET/HEAD + `ServeContent`，同时服务视频与音频预览；`prefetch.go` 有界预读（首填 64 KiB、续块 2 MiB、单路 ≤2 MiB、全局 16 MiB、按 Range span 截断、超预算降级 32 KiB 直读、Seek 丢缓冲），`cache.go` 提供有界短期块缓存以加速 Seek。
- **下载**（`app/download.go`）：全局单任务（单普通文件或多选普通文件批量下载到指定本地目录，不含文件夹）；`.part` 校验字节后原子改名；流水线 `512 KiB × 2`（首块 64 KiB、尾探 32 KiB、短读回顺序）；保存框单飞并捕获 `SessionGen()`。
- **拖出与框选**：仅普通文件、`transfer.Copy`；混合架构——已缓存时直出 `CF_HDROP`，未缓存时 Windows 原生 OLE 虚拟文件流式拖出（`CFSTR_FILEDESCRIPTORW` + `CFSTR_FILECONTENTS` + `IDataObjectAsyncCapability` + 单例 MTA `IStream`，0 延迟一次手势、无临时文件）；`Ctrl+C` / 右键“复制文件”经 `StartCopyFiles` 暂存（会话临时目录、`Shutdown` 清理，键 `gen+path+size+mtime`，`ReadAt ≤512 KiB`、并发 ≤2、Windows 文件名清洗/去重）并写入剪贴板 `CF_HDROP` 与状态栏可拖出卡片（带进度/取消）。`IsStagedDragPath` 拦自拖回上传。列表启用 `Table.DragSelect()`，普通文件图标+名称合并为连续拖拽区且 `DragStartDistance(2.5)` 抢先于 `DragSelect`（`3` DIP）；大图标整卡可拖且 `OnPointer` 守卫保持多选。
- **预览**：单击只选，双击 / Enter / 菜单走 `requestPreview`。`.ts` 先走文本预检（非二进制 → TS 文本，二进制 → 视频）。文本预检 ≤256 KiB（`ReadText` 先 ≤8 KiB 嗅探，确认文本才单缓冲分配；`BytesRead` 在 UTF-8 修复前记；声明超限且读满才标 `Truncated`，支持切换「末尾 256 KiB」Tail 查看）。Markdown 仅 `http/https/mailto` 经 `SafeToOpen` 放行，禁外部资源与 HTML/JS，留 `PreviewModel.Text` 且懒建源码 `editor.State`。图片上限 64 MiB / 16384 px / 1 亿像素、JPEG APP1 EXIF 方向；后台 `DownscaleImage(≤4096)` + 后台 `ui.NewBitmap`，Model 留原始尺寸，支持同目录前后切图。音频预览走 Windows Media Foundation 纯音频引擎（`audio_player_windows.go` / `preview_audio.go`，复用 `internal/stream` 短期块缓存）。
- **视图与所有权**：文件夹总排文件前；`FilterHidden` 无过滤直接借用只读切片；`SortEntries` 复制输出；`SyncSelection` 接管切片所有权（`SelectionChanged` 先复制）；`dircache.go` 维护按窗口隔离的 SWR 目录缓存与滚动位置记忆。`App.Notify`（5 s 被动提示）与 `Banner`（断线 / 可操作错误）分离。

## MyGo `v1.0.0-beta.18` 要点

- view 只跑一次；状态用 `Signal / Store / Memo`，动态结构用 `Show / For / ForStore / Dynamic`，勿在 view 主体裸 `.Get()`。
- 信号与元素仅主线程读写；goroutine 禁调 `ui.Current()`，先捕获再 `Post`。
- 原生对话框在 goroutine 调，结果 `Post` 回主线程并校验代次。
- `*ui.VideoPlayer` 仅主线程调用；变更 / 重试 / 错误 / 关闭 / 退出显式 `Pause / Close`。
- Markdown 用 `richtext.EditorBase.OnLink`（`SafeToOpen`）；UI 测试用 `ui.NewTester` + `Advance`（不 sleep），断言 `Untracked()` 与 `StaticEffects()` 为空；改 UI 必跑 `go tool mygo vet ./...`（勿用 `OwnedWrite` 乱压）。

## 不要重做的“优化”

- 不删 `PreviewModel.Text`，不做 Markdown 降级或可取消解析；`ReadText` 与 `sftpfs` scratch（4 MiB 分块已封顶）不用 `sync.Pool` 或 `unsafe.String`。
- 不做图片流式解码、`ReleasePixels`、动态视口重缩放或降 1 亿像素上限；不加折叠键表、`SortEntries` 复用、全局内容缓存或本机持久缩略图缓存；不为内存 / 吞吐关共享 SFTP Client。

## 协作与文档约定

- 除非用户明确要求，不执行 `git commit` / `git push`。
- `README.md` 只面向最终用户；工程信息只维护在本文件。

# AGENTS.md — Linux File Look 开发指南

本文件是仓库内 AI/开发者的工程约定。`BUILD_SPEC.md` 已删除，不再恢复；`README.md` 只写给最终用户（小白），工程信息只维护在这里。

## 项目是什么

Windows x64 原生桌面小工具（MyGo 原生 UI，无 WebView）：通过 SSH/SFTP 浏览 Linux 主机文件；普通浏览只读，主连接上的文件写入只来自用户显式把本地文件/文件夹拖进窗口上传到当前显示的目录；另可由用户显式在目录上右键打开交互式远程 Shell。

- 唯一活动连接；多个同级的浏览窗口 / 标签页共享同一连接，没有主窗口；标签可重排、拖出为独立浏览窗；目录可在新浏览窗打开。
- 预览在独立只读查看窗：文本 / 代码（行号、软折行、语法高亮）、Markdown（默认只读富文本，可切源码、带行号与高亮）、图片、视频；同一路径只开一个查看窗，再次激活只聚焦。
- 其他：Quick Access（按连接固定目录）、单文件下载到本地、复制远程路径、右下角被动通知与顶部横幅、拖拽（滑动框选、拖出复制到资源管理器/桌面、从资源管理器/桌面拖入上传）。
- 目录双视图（每个标签独立记忆，随标签复制继承，不写入配置）：顶部工具栏右侧两个图标左右切换「列表视图 / 大图标视图」。列表保持原详细信息表格（列头、修改时间/类型/大小、拖动列宽与表头排序）；大图标视图使用 MyGo 虚拟化 `GridView`，单元格只显示大图标/大缩略图和最多两行居中文件名，不显示详情列，默认按同一 `SortOrder` 排列，支持单击/Ctrl/Shift/方向键选择、双击/Enter 打开、右键单元格/空白区菜单、图标或文件名拖出；切换视图保留选区且不重新列目录。
- 设置（左侧栏底部与“连接/断开”“管理连接…”并列，不在顶部工具栏或单列缩略图入口）：① 从已保存连接中选一个默认连接；设置后下次启动自动使用已保存凭据连接并进入起始目录（未保存必需凭据时只显示顶部错误横幅，不弹窗、不循环重试）。② 按连接开关图片缩略图 helper；打开开关先显示原显式同意说明，确认后才部署；关闭立即恢复图片原图标。启用后在开关下方显示远端 `hello_ack` 返回的版本/构建号和运行状态（正在启动 / 运行中 / 未运行），并保留服务端缓存用量、刷新与清空。
- 可选缩略图 helper（默认关闭，按连接显式启用）：同一份 128 px 以内缩略图同时用于详情列表普通图片行的 22 DIP 固定槽位（19 DIP 原图标回退）和大图标视图的 124 DIP 展示区（96 DIP 原图标回退）；首版只有 `list` 档。它使用独立 Rust Linux helper、独立伴随 SSH 连接与账号私有服务端缓存，不改动主 SFTP 浏览路径。
- 打开 Shell：连接后右键文件夹，或右键列表/网格空白处，选择「打开 Shell」，会在独立终端窗口里打开远端登录 Shell，工作目录为该文件夹（空白处按单选目录或当前目录）。终端由 MyGo 内置 `plugins/terminal`（Ghostty 的 libghostty-vt）呈现，复用主连接的认证与主机密钥校验，不另存凭据。
- 明确不做：除拖入上传外的远程写操作（远程删除 / 重命名 / 编辑保存 / 新建空文件或目录）、任意远程命令/脚本执行接口（仅保留用户显式打开的交互式 Shell）；额外视图档位（中等/小图标、平铺/内容视图）、自定义缩略图尺寸、视频缩略图、文件夹拼图、文件搜索、多连接并发、分栏、文件夹或批量下载、断点续传、PDF / Office / 压缩包 / 十六进制预览、插件、本机持久缩略图缓存、自动更新、多语言、自定义主题、托盘 / 开机启动 / 系统右键集成、SSH config / agent / ProxyJump / 端口转发 / 键盘交互认证、非 Windows x64 平台。不要为“顺手”加需求。

## 硬性不变量（改动必须保持）

**只读与安全**

- 主 SFTP 浏览层保持只读：`remote.FS` 仍只有 `RealPath / List(ReadDir) / Stat / Open(只读) / Close`。浏览、预览、下载、拖出暂存、缩略图主路径不得导入或调用任何 SFTP 写 API，也不得调用 ShellFS；这些路径不执行远程命令，不把远程路径拼进 shell。远程路径一律用 `path`（POSIX），禁止 `filepath`。
- **拖入上传是唯一的主连接写路径**（`internal/app/upload.go`、`internal/remote/upload.go`、`internal/remote/sftpfs/upload.go`）：只在用户把本地文件/文件夹从资源管理器或桌面拖进已连接的浏览窗口并松手后触发，目标固定为该窗口当前活动标签正在显示的目录（要求 `Phase==Connected`、`NavPhase==NavReady`、绝对 POSIX 路径），不接受任意远程目标路径或远程命令。写接口单独定义为可选 `remote.UploadFS`（`MkdirAll / Create / Remove / Lstat / RenameNoReplace / Replace / Rename` 兼容保留）；`Replace` 仅在服务器支持 `posix-rename@openssh.com` 时原子替换，不支持时返回可由 `errors.Is(err, remote.ErrReplaceUnsupported)` 识别的错误。由 `sftpfs.Client` 通过 SFTP 实现；所有调用沿用 `callWithContext` 取消隔离，取消只关闭本次上传句柄、绝不关闭共享会话；`fileWriter` 写缓冲私有拷贝，取消后立即返回 `KindCanceled`；ctx 未取消时 `Close` 等待真实 CLOSE 结果并分类返回断线/权限等错误，取消或失败后的远端清理用独立的 5 秒超时上下文尽力删除临时文件。
- **交互式远程 Shell（用户显式触发）**（`internal/remote/shell.go`、`internal/remote/sftpfs/shell.go`、`internal/app/shell.go`、`internal/ui/shell_terminal.go`）：只有目录行或列表/空白处的右键「打开 Shell」会调用可选的 `remote.ShellFS`；普通文件单元格不显示该项，选择文件时空白处打开当前目录，单选目录时打开该目录。`sftpfs.Client.OpenShell` 必须复用当前已认证且严格校验过主机密钥的 SSH Client，通过 `NewSession + RequestPty("xterm-256color", 24, 80) + Start` 新建独立 session channel，不新建未校验连接、不读取额外凭据、不提供任意命令 API。远端命令固定为 `exec /bin/sh -c <脚本>`，脚本仅 `cd -- <单引号转义后的绝对目录> && exec "${SHELL:-/bin/sh}" -l`；目录必须为无 NUL 的绝对 POSIX 路径，按单个 shell 字面量转义，禁止插值。窗口缩放经 `WindowChange(rows, cols)` 通知远端。`ShellSession` 独立于浏览标签/预览，关闭窗口或退出 Shell 只关闭本次 channel，绝不关闭共享 SSH/SFTP；`teardownSession`（断线、重连、Shutdown）幂等关闭全部 Shell 与终端窗口。`OpenShell` 在后台执行，迟到/取消结果校验 `closed/gen/Phase/ctx` 并关闭迟到 `ShellConn`；失败只发 `NoticeWarning`「无法打开 Shell」，取消静默。UI 用 MyGo `plugins/terminal`（libghostty-vt）挂载 `Options.Conn`，不自写 VT 仿真器。
- 上传规则：本地只接受普通文件和文件夹（递归；符号链接、Windows NTFS Junction/Mount Point 等 `ModeIrregular`、设备、FIFO 等跳过并计数；名字必须是安全 basename，拒绝空、`.`、`..`、含 `/`、`\` 或 NUL）；`App.StartUploadDrop` 入口过滤 `IsStagedDragPath` 的暂存副本并去重。本地扫描与远端检查都在后台 goroutine 进行。每个文件先写入目标目录下的隐藏临时名 `.lfl-upload-<16hex>.part`，完整写入并 `Close` 成功后才安装到最终名：未确认覆盖的新文件使用不替换目标的 `RenameNoReplace`；已确认覆盖同名非目录条目时只调 `Replace`（`posix-rename`）原子替换，失败/取消不先删原目标；仅服务器明确不支持 `posix-rename` 时才用隐藏备份回退（原目标 → backup、temp → target(no-replace)、失败/取消恢复 backup，成功清理 backup）。取消、失败或断线必须关闭句柄并尽力删除临时文件，未完成的上传不得破坏已存在的目标文件。远端预检与后续类型检查一律用 `Lstat`，不跟随最终符号链接（含悬空链接）；符号链接按冲突处理且绝不静默合并或跟随写入；本地不同输入产生的重复相对路径报失败，不允许后者静默覆盖前者。远端已存在同名文件（或目录/文件类型冲突）时，必须在后台预检后通过 `UploadPrompt` 让发起窗口弹出确认（「覆盖并上传」/「取消」）；未确认前不得创建临时文件或改动目标；用户取消、关闭确认框或关闭发起窗口都按取消处理。已存在的真实同名目录静默合并；目录覆盖普通文件时确认后先 `Remove` 冲突文件再 `MkdirAll`，遇到断线/取消立即终止批次；**用文件覆盖远端同名目录统一拒绝（含空目录，提示“不能用文件覆盖远端同名目录”，确认后也不创建临时文件）**。上传批次串行执行并支持 FIFO 排队；状态通过 `Upload` 信号显示在状态栏（当前文件名/目标/已写/总大小/序号/可取消），`CancelUpload` 取消当前批次并清空队列；上传成功后刷新所有正在显示目标目录的就绪标签并保留其选区，完成/部分失败/失败/取消用 `Notice` 汇报；断线/退出取消全部上传并清理状态，不自动重试。
- **拖出到资源管理器/桌面**（`internal/app/dragout.go`、`internal/ui/filedrag.go`）：只允许普通文件（`IsOrdinaryFile`）；选中的普通文件集合在按下的行属于选区时生效，否则只拖该文件；目录/符号链接不参与。系统拖源只能提供本地真实路径（`transfer.FileData`，Windows 上为 `CF_HDROP`），因此先把远程文件以只读方式暂存到应用私有的本地临时目录（`os.MkdirTemp` 会话目录，`os.Shutdown` 时 `RemoveAll`）：缓存键为 `gen + path + size + mtime.UnixNano`（连接代次隔离；断线/重连清空索引并取消在途，已交付 Explorer 的磁盘副本保留到 Shutdown）；入口 `slices.Clone(entries)`，后台完成回调校验 `!closed && gen==a.gen && Phase==Connected`；单次 `ReadAt` ≤512 KiB，全局最多 2 个文件并发暂存；先写 `.part`、核对已写字节数与列出的 `Size` 一致后改名；文件名按 Windows 规则清洗（非法字符替换 `_`、去尾部点/空格、避开 `CON`/`CON .txt` 等保留名），暂存副本在应用退出前保留供资源管理器异步复制。拖出只允许 `transfer.Copy`（禁止 Move/删除源）；若暂存未就绪，拖拽阈值触发时立即返回空数据让本次系统拖拽快速失败并后台暂存，完成后仅当主鼠标键仍按下（Windows `GetAsyncKeyState`，按 `SM_SWAPBUTTON` 选择物理左/右键）才用 `Window.StartDataDrag` 在光标处启动真正的系统拖拽，否则只发「文件已准备好」提示、下次拖拽命中缓存；暂存失败/取消发相应提示或静默忽略，断线取消在途暂存并丢弃失败缓存项。`IsStagedDragPath` 先绝对化并尽力解析符号链接/8.3 短路径，Windows 下大小写不敏感；应用自己的暂存目录路径被拖回本应用窗口时 UI 阻止覆盖层、`App.StartUploadDrop` 再次过滤，绝不把暂存副本再上传。`dragStager.closed` 防止 Shutdown 清理后重建目录。
- **滑动框选与拖出手柄**（`internal/ui/shell_filelist.go`）：文件表启用 MyGo `Table.DragSelect()`，在文件名文字以外的行区域（短文件名后面的空白或其他列）按住滑动按 Shift-click 语义选择连续行（支持 Ctrl 追加、边缘自动滚动）；普通文件行的**图标与文件名文字**是拖出句柄，只在图标 Box 与名称 Text 上挂 `DragDataFrom`，其他元素/单元格不得挂拖源（否则会抢占 DragSelect 手势）。名称 Text 必须 `Shrink(1)` 而不是 `Grow(1)`：短文件名保持内容宽度、让名称列空白仍可框选；超长文件名才收缩并在列内裁切，不得撑破列宽或挤动后续列。鼠标悬停图标/文件名显示抓手光标，图标 tooltip 与文件名 tooltip 都提示可拖出；行高、列、缩略图槽位、排序、右键菜单、双击预览保持不变。
- 拖入放置目标（`internal/ui/shell.go`、`internal/ui/upload.go`）：`OnDataDrop`（`transfer.FileList`，只允许 Copy）+ `OnDataDragOver` 挂在窗口根内容列上，另挂 `OnFileDrop` / `OnFileDragOver` 兼容旧式文件拖放；放置点使用该窗口 `ActiveTabPeek()` 的当前目录。拖入悬停时通过 `dropOver` 信号在列表窗格显示“松开以上传到当前目录”覆盖层（仅已连接且目录就绪时显示），离开/放下即隐藏。覆盖确认对话框（`uploadUI`）只由发起窗口弹出，每个窗口一个 watcher，关闭/取消/窗口清理都回答拒绝，避免 worker 永久等待。状态栏上传卡片（文件名、字节数、进度条「上传进度」、按钮「取消上传」/「取消中…」）与下载卡片并存且互不干扰。
- **可选 helper 的受限写/执行例外**（仅 `internal/thumbhelper` 伴随连接与 Rust helper）：必须默认关闭、用户按连接显式同意后才部署；主连接已确认的服务器公钥（`sftpfs.Client.ServerKey()`）原样钉定伴随连接，禁止再次询问、跳过校验或接受不同密钥；拒绝 `root`（客户端用户名与 helper `geteuid()==0` 双重拒绝）。只允许向新建的私有会话目录上传固定内置二进制（`O_EXCL`、目录 `0700`、文件 `0700`，回读 SHA-256 与内嵌清单一致），再执行固定安全字符路径与固定参数 `--stdio`（exec 字符串不得包含列表路径或任何用户输入；架构探测只用固定 `/bin/uname -m` / `/usr/bin/uname -m`）。不安装 daemon/systemd/cron、不监听端口、不 fork/exec 其他程序、不联网、不改用户文件。helper 唯一允许的远端写入是本次临时安装和账号私有缓存/临时文件；关闭、断线、重连、退出时终止进程并精确清理本次安装（不删其它会话目录）。
- 内嵌 helper 清单固定 Rust 工具链、`Cargo.lock`、版本、build id、协议、能力与两个架构的 SHA-256；运行时绝不联网下载二进制。伴随 SSH、上传、握手或运行失败只停用 helper 并恢复图标，不关闭/影响主 SFTP，不自动重试形成风暴；重连若仍有有效启用偏好最多自动尝试一次，失败后需用户显式重试。
- helper 仅走 stdin/stdout 版本化二进制协议 v1（`docs/THUMBNAIL_HELPER_PROTOCOL.md`）：帧硬上限 65536 字节，固定请求 id/序号，信用流控（未消费 ThumbData payload ≤2 MiB），支持取消、缓存查询/清空、握手自证版本/build/摘要/协议/能力；畸形帧、协议错误、超时或崩溃只关闭伴随会话并回退。不提供通用读取/任意命令/RPC。源路径必须是规范绝对 POSIX（无 NUL、空段、`.`、`..`、尾斜杠），只读 `O_NOFOLLOW|O_CLOEXEC` 打开普通文件，拒绝最终符号链接/目录/设备/FIFO，核对 listing 的 size/mtime 秒与打开前后 `dev/ino/size/mtime_ns/ctime_ns`，变化返回 `source_changed` 且不返回旧图。
- 服务端缓存是唯一持久缓存：位于 `${XDG_CACHE_HOME:-$HOME/.cache}/linux-file-look/thumbs/v1/`，目录 `0700`（父目录 setgid 时可继承 setgid，但 group/other 位必须为 0）、文件 `0600`，校验属主/权限，使用 `openat`/`fstatat`/`renameat`/`unlinkat` 等不跟随被替换符号链接；遍历 entries 必须用独立 `openat(".")` 目录描述符（不能 `dup` 共享偏移），`readdir` 前清 errno 并检查错误；键由规范路径、源身份（dev/ino/size/mtime_ns/ctime_ns）与规格/算法版本组成；固定头部含 key/payload 摘要与 CRC 校验，坏项/版本不符按 miss 重算；同目录临时文件 + fsync + 原子改名，多进程并发安全；容量默认 256 MiB、TTL 默认 30 天，按 LRU 淘汰，只扫描缓存 entries；`cache_ttl_secs==0` 完全禁用持久缓存（不打开/读写/维护现有目录）；启动全量 reconcile，`store()` 不每写全量扫描、仅按预算淘汰，跨进程 reconcile 与过期临时文件清理收敛到低频 maintenance；坏项/不安全项（符号链接、属主/类型/权限不符）才删除，瞬态 I/O 错误（EMFILE/ENFILE/ENOMEM/EIO 等）按 miss 不删有效项并重试 EINTR；缓存不可写/不安全/满时仍可“只生成不落盘”；清空只删自己的缓存 entries 且统计只计实际成功项，不碰用户文件、安装目录或其它应用目录。
- 缩略图行为：仅当前可见的普通图片项请求（列表 `Table` 和大图标 `GridView` 的虚拟化挂载/卸载驱动，视口顺序、同路径去重、全局并发最多 2、滚走或切视图取消）；槽位保留到后台 `sess.Thumbnail` 真实返回才释放，`StatusBusy/StatusCanceled` 不写入永久失败表，允许重新调度；目录内容先显示，不等缩略图；迟到/取消结果按 `!closed && gen==App.gen && thumbEpoch 匹配 && Phase==Connected` 静默丢弃。`initThumbnails` 保留已解析的 `config.json`/`Options.ThumbnailSettings`，仅零值回退默认；`RefreshThumbnailCache`/`ClearThumbnailCache` 在 `go func` 前捕获 `connCtx`；`startThumbnailHelper` 的后台返回/回调与 Shutdown 通过原子接管，关闭/过期会话不会在 Shutdown 期间 `WaitGroup.Add` 或泄漏。客户端解码有 recover/格式/尺寸校验并扣减覆写缓存字节。同一份缩略图最大边 96–128 px（默认 128），列表 22×22 DIP 槽位、网格 124×124 DIP 展示区均等比 `Contain` 不裁切不变形；JPEG/PNG/GIF 首帧/WebP/BMP，仅 JPEG APP1 应用 EXIF orientation（其他格式不读取元数据），透明源必须输出 PNG 保留 alpha，GIF/WebP 动画只取首帧；编码输出 ≤128 KiB，源默认 ≤32 MiB、≤32 MP、单张约 2 s，可配置且严于手动预览。失败/超限/取消/未启用/不可用都显示原图标；客户端不通过 SFTP 下载原图、不在 UI 线程解码、不保留原图大小缓冲，仅保留有界内存 LRU（192 项 / 8 MiB 估算）且无本机持久缓存。手动打开查看窗的预览逻辑与上限保持，另按下条补 JPEG EXIF 方向。
- 主机密钥必须严格校验：应用自有 `known_hosts`；首次未知主机需用户确认（显示 `host:port`、算法、SHA-256 指纹）；不一致 / 吊销直接拒绝连接；严禁 `InsecureIgnoreHostKey` 或任何跳过开关。首次信任写入失败仍可完成本次连接，但必须警告“下次会再次询问”。`HostKeyRequest.WindowID` 标记发起连接尝试的浏览窗：UI 只在该窗弹指纹框，关闭该窗只拒绝属于自己的未决请求；`SubmitConnectionForWindow` / `ReconnectForWindow` / `RunBannerActionForWindow` 显式传入窗口 ID，旧方法包装为归属首个浏览窗，`AutoConnectDefault` 归属启动首窗。
- 秘密（密码、私钥口令、私钥内容）绝不写入 `config.json`、日志、错误文本或 URL；走 `mygo.Secrets`（Windows 凭据管理器），固定键 `conn/<id>/password`、`conn/<id>/key_passphrase`。保存失败只发警告，不阻断本次连接。
- 启动自动连接只能使用 `default_connection_id` 指向的已保存连接及其已保存凭据；每个 App 进程最多尝试一次，由启动窗在 dispatcher 安装后 `Post` 触发。缺失密码/口令时保持未连接并显示可操作横幅；不得绕过主机密钥首次确认或严格校验，不得把密码写入配置/日志。删除默认连接时必须在同一次配置保存中清空 `default_connection_id`；配置里的悬空 ID 启动时丢弃。
- 视频流服务（`internal/stream`）只监听 `127.0.0.1:0`；每个查看窗一个独立随机 token（≥24 字节 `crypto/rand`，base64 URL-safe 无填充，32 字符），URL 形如 `/v/<token>`，不含远程路径；多 token 并存，`Revoke(id)` 只撤销自己，`RevokeAll/Close` 撤销全部；未知或已撤销 token 返回 404；仅接受 GET / HEAD；Range 由 `http.ServeContent` 承担（200 / 206 / 416 / HEAD）；每个 HTTP 请求独立 Open 一个只读句柄，不落盘、不整片读入内存；撤销或客户端断开时取消在途请求并关闭句柄。**有界预读**（`prefetch.go`）：内容读取层用单缓冲按需预读，单次 `ReadAt` 最大 `streamPrefetchChunk=2 MiB`，首次及每次 Seek 后首次填充为 `streamPrefetchInitial=64 KiB`，随后按 2 MiB 分块（每块让 `pkg/sftp` 并发取满 64 个 32 KiB 包）；只读当前响应 byte span 内字节（镜像 `ServeContent` 的 Range 解析：单段/多段各段起点按段长截断，无 Range、无效/被忽略 Range、If-Range 或总和超过文件时按整文件；`windowEnd(pos)` 匹配包含 `pos` 的全部 span `[start,start+length)` 并取最紧终点，续读块不越过当前段尾；`pos` 不在任何段内时只受文件尾约束，绝不截断数据）；Seek 丢弃旧缓冲并重置首填；全局预读缓冲预算 `streamPrefetchBudget=16 MiB`（并发请求按缓冲容量预留，不足时降级为 32 KiB 基线直读且不占预算；HEAD 不预留；请求结束/撤销/关闭时 `release()` 归还，幂等）；单路预读缓冲 ≤2 MiB、无后台 goroutine、不整文件读入内存、不关闭共享 SFTP 客户端。`trackedReadSeeker` 只把裸 `io.EOF` 当正常结尾；被分类远程错误包装的 `io.EOF` 记录并上报原错误，不转成 `ErrUnexpectedEOF`；提前裸 EOF/短读中止响应、通知并关闭句柄。
- 下载：仅单个普通文件；先写 `<目标>.part`，校验写入字节数后原子重命名；取消 / 失败清理 `.part` 且不破坏原目标；全局同时只允许一个下载任务；取消 / 断线 / 退出都要清理。**读取流水线**（`internal/app/download.go`）：单次 `ReadAt` 最大 `downloadReadChunk=512 KiB`，初始块 `downloadInitialChunk=64 KiB`（单独发出，降低首进度延迟且不与投机读竞争），最多 `downloadReadSlots=2` 个在途读取（总缓冲 1 MiB；结果按发出顺序写入本地文件与上报进度）；已知大小按剩余字节截断尾块，已知字节读完后发 `downloadTailProbe=32 KiB` 探测是否变长（探测未返回前不投机越过已知大小；确已变长后按整块续读至 EOF 并报大小变化）；未知大小始终整块读；短读（`n<requested` 且无错误）重同步到实际字节并退回顺序读取、丢弃投机结果；零进度返回 `io.ErrNoProgress`；只有裸 `io.EOF` 是正常结尾，wrapped EOF 原样传播；取消立即停止并关闭句柄/清理 `.part`（在途读取由句柄关闭解除）；主 goroutine 在关闭 reader 后用局部 WaitGroup 等全部读取子 goroutine 退出再释放后台计数。进度上报与读取块大小解耦，保持约 100 ms / 1 MiB 节流。保存对话框单飞（全局 `downloadDialogOpen`）并在打开前捕获 `SessionGen()`，回调只调用 `StartDownloadEntryForGen(gen, entry, dest)`；代次过期/断线时静默忽略，不创建文件也不改写 Banner。
- Markdown 预览：只有 `http / https / mailto` 链接经 `SafeToOpen` 交给系统打开；解析时把 `javascript: / vbscript: / data:` 剔除为文本；不加载内嵌图片或任何外部资源，不执行 HTML / 脚本；源码视图里的链接只是文本。

**预览规则**

- 单击只选择，不读取；双击 / Enter / 右键预览才打开查看窗。`requestPreview` 是所有入口（激活、`OpenViewer`、批量预览）共享的唯一策略。
- 分类按最后一个扩展名（不区分大小写；仅有一个前导点的隐藏文件如 `.md` 不算有扩展名）：已知二进制集合 → `KindOther`；图片 `.jpg .jpeg .png .gif .webp .bmp`；视频 `.mp4 .m4v .mov .mkv .webm .avi .ts .m2ts`；其余为文本候选。Markdown 扩展名：`.md .markdown .mdown .mkd .mkdn`。`.ts` 是歧义视频扩展名（`IsAmbiguousVideoExt`）：仍属视频扩展名，但不直接开视频窗，须先走下一行的文本预检；`.m2ts` 等其它视频扩展名保持同步开窗。
- 文本候选先做单次后台预检（同一路径并发请求合并，不重读）：最多读前 `256 KiB`，先嗅探前 `8 KiB`；含 NUL 或非法 UTF-8 字节比例 >10% 判为二进制 → 丢弃结果、不建窗、不注册。单个激活只发定向 `NoticeInfo`「不支持预览此类型」；批量只计入跳过数。空文件与读取错误仍建可重试查看窗并复用预检结果。文件声明大小超过 256 KiB 且**实际读满 256 KiB** 才标记 `Truncated`（文件缩小遇正常 EOF 不误报截断）。`.ts` 与文本候选走同一预检：非二进制（含空文件）→ 文本查看窗（TypeScript 高亮）；二进制 → 视频查看窗（`stream.Activate`，批量计入已打开而非跳过）；读取错误 → 可重试文本查看窗，Retry 读到二进制时提升为视频查看窗。查看窗记录解析后的 kind（`Viewer.Kind()`），重试 / 断线恢复 / 窗口尺寸都用它，不重新按扩展名分类。
- **`ReadText` 单内容缓冲契约**（`internal/preview/text.go`）：先按嗅探上限（≤8 KiB）分配并读取；判为二进制立即返回（只付嗅探缓冲，256 KiB 带 NUL 样本约 8 KiB/op）；确认是文本且还有后续内容时，才按 `contentLimit` 一次分配精确大小的内容缓冲，拷入前缀并把余下内容读进同一缓冲（不再有 `first`/`rest` 临时切片）。`BytesRead` 必须在非法 UTF-8 修复前记录（替换为 `�` 可能扩长）；仅当 `!utf8.Valid(buf)` 才调用 `bytes.ToValidUTF8`，合法 UTF-8 跳过修复；最终 `string(buf)` 是普通转换。**不要**改用 `unsafe.String`，**不要**引入 `sync.Pool` 或额外的整份临时缓冲；短读/EOF/未知大小探测与 wrapped `io.EOF` 语义保持不变。
- 多选批量预览：N 计所选普通文件（含已知二进制，不含目录 / 符号链接）；全部探测与打开结算后，仅当跳过数 K>0 时在发起标签当前浏览窗发一条汇总通知；标签关闭 / 断线 / 取消时不发通知、不建迟到查看窗。二进制 `.ts` 打开视频查看窗并计入已打开，不算跳过。
- **图片解码上限不变**：远程大小 64 MiB、单边 16384 px、总像素 1 亿（解码前用 `DecodeConfig` 拒绝超限声明）；GIF 只显示首帧；损坏 / 超限给错误说明与下载入口，不崩溃。JPEG 主预览解析 APP1 EXIF Orientation（1..8，纯 Go、无新依赖；损坏/越界/非法值安全忽略为正常方向），解码后应用旋转/翻转；方向 5..8 交换宽高，`ImageWidth/ImageHeight` 报告校正后的原始尺寸。**显示位图另降采样**：`runPreviewTask` 在后台完成 `DecodeImage` 后调用 `DownscaleImage(img, preview.ImageDisplayMaxSide)`（`ImageDisplayMaxSide=4096`）：任一边 >4096 时按原宽高比用 `ApproxBiLinear` 缩到单边 ≤4096 的紧致、零原点、预乘 `*image.RGBA`（至少 1 px，不放大；两边都 ≤4096 时原样返回不复制），随后仍在后台 goroutine 内调用 `ui.NewBitmap(display)`；UI 线程 `finish` 只发布已准备好的 `*ui.Bitmap` 与原始尺寸，**不在 UI 线程做图片转换**。`PreviewModel.ImageWidth/ImageHeight` 始终是解码后的**原始**像素尺寸（头部显示原始尺寸），显示位图大小可更小。此优化只降长期常驻，**不保证瞬时峰值下降**（全尺寸解码图与缩小 RGBA 仍会短暂同时存活，且文件 `buf` 仍可达 64 MiB）；流式解码、`ReleasePixels`、动态视口重缩放与降低 1 亿像素上限均明确不做（见「内存优化」节）。
- 文本 / 代码视图用 MyGo 只读 `ui/editor`（`ReadOnly`、`SoftWrap`、`LineNumbersOn`，关闭折叠 / 当前行 / 自动闭合 / 光标等编辑装饰）；行号由 gutter 绘制，不进入复制文本。语言识别入口是 `preview_language.go` 的 `previewSourceLanguage`：先用 `editor.LanguageForText`（文件名 / 扩展名 / shebang），识别不到再映射预览补充的名字（`.jsonl/.ndjson/.geojson→JSON`、`.es6→JavaScript`、`.phtml→PHP`、`.ru→Ruby`、额外 shell 启动文件、`Dockerfile.*`/`Containerfile.*`、`Makefile.*`、`cpanfile`、`bun` shebang→JavaScript 等；`.json5/.jsonc`、`.bashrc`、`.envrc` 已由 MyGo 内置识别），并使用 MyGo 没有的脚本/配置语言：PowerShell（`.ps1/.psm1/.psd1`，`pwsh/powershell`）、Windows 批处理（`.bat/.cmd`，自写逐行 tokenizer：`::`/`REM` 注释、`%var%`/`!var!`、标签、关键字、字符串）、Perl（`.pl/.pm`，`perl`）、AWK（`.awk`，`awk/gawk/mawk/nawk`）、dotenv（`.env`、`.env.*`、`*.env`）；均为纯着色定义，不执行也不改文本，MyGo 内置语言优先。预览主题在 MyGo 默认配色上给 `TokenVariable` 加深/浅色强调色（shell、PowerShell、批处理、Perl 的变量可见）。识别不到只显示行号。Markdown 非空且已解析时顶部显示「预览 / 源码」分段（默认预览；切换不重读、不改 `PreviewModel`；新模型 / 重试重置为预览；源码侧强制 Markdown）。**Markdown 源码编辑器懒建**：源码切换需要原始 `p.Text`，因此保留 `PreviewModel.Text`（不要在 Markdown 分支删除原文）；默认预览只创建一次渲染文档 `richtext.NewDocument(MarkdownText)`，不预建 editor 源码 `State`；首次切到「源码」时才用原始文本构建只读 `editor.State`（强制 Markdown 高亮）并在该查看窗/模型生命周期内复用，来回切换不重建。不做病态文档降级、不取消 `ParseMarkdown`（纯函数无 context；解析仍在后台预览任务/槽内，见内存优化节）。

**生命周期、线程与取消**

- MyGo 原生 UI 是 1.0 模型：信号只能在主线程写（事件处理器、`ui.Watch` apply 等）；后台结果经 `Post` / `App.dispatch` 回主线程。所有异步结果必须校验 `!closed && gen == App.gen && req/seq 匹配 && Phase == Connected`，过期或取消的结果静默丢弃；取消不显示成用户错误。
- 每个标签、查看窗、文本预检、批量预览、下载、符号链接解析都有独立取消与请求序号；新请求取消旧请求。
- **预览并发预算（K=2）**：`App.previewSlots` 是全局容量 `previewTaskSlots = 2` 的信号量，只包 `runPreviewTask`（文本探针、文本/Markdown 解析、图片解码/缩小/`ui.NewBitmap`）；`defer release()` 在任务函数返回时先还槽，再由调用方 `dispatch` 结果到 UI 线程，后台进度不依赖 UI 队列。不要把容量降到 1：被取消但仍阻塞的旧读取可能占着一个槽，重试/重开的查看窗还需要另一个（`TestPreviewBudgetAllowsReopenWhileCanceledReadHoldsSlot`）。取槽在后台 goroutine，不得在 UI 线程阻塞等待。
- **预览 gate/epoch 两阶段作废**：每次查看窗 reload 创建独立 `previewGate`，每个 `previewProbe` 自带 gate，并捕获当前 `App.previewEpoch`。所有批量取消（关闭标签、取消批次、断线、重连、Shutdown、Viewer reload/Close）必须先原子失效 gate 并/或递增 `previewEpoch`，**再**取消共享 context（context 向子节点传播不是原子的，先释放槽可让排队兄弟漏跑）。`acquirePreviewSlot` 取到槽后复核 `ctx.Err()==nil && gate.isValid() && previewEpoch.Load()==epoch`，失败立即还槽并返回 `context.Canceled`，在 `fs.Open` 之前退出（零 I/O）；之后新建任务捕获新 epoch 仍可运行。`cancelPreviewBatch`/`cancelPreviewBatchesForTab`/`cancelAllPreviewWork` 只失效将失去最后一个活跃 listener 的 probe，仍被其它标签/直接请求/存活批次共享的 probe 保持有效。新增取消路径必须保持“先失效、再 cancel”并补 `preview_gate_test.go` 类确定性断言（`a6d4be9` 修复的正是取消扇出前未关闭排队闸门）。
- 取消隔离（`sftpfs`）：单个操作取消绝不关闭共享 SSH/SFTP 客户端。无 context 的 `pkg/sftp` 阻塞调用放 worker goroutine，`ctx.Done()` 时立即返回 `KindCanceled` 并丢弃迟到结果（迟到 `Open` 句柄异步关闭）；`List` 在 worker 内用后台 ctx 让 worker 自行收尾；reader 的取消 / `Close` 只标记自身并让阻塞的 `ReadAt` 返回取消，在途读取退出后异步 CLOSE 自己的句柄。只有显式断开、退出或真实传输丢失才 `Client.Close` 并归类 `KindDisconnected`。
- 错误分类：只有**裸露的** `io.EOF` 是正常文件结尾；被分类远程错误包装的 `io.EOF` 必须原样传播，不得当 EOF / 截断（`ReadText`、图片整读、`readAtFull`、reader 都遵守）。
- 通知 vs 横幅：被动提示 → `App.Notify` / `notifyWindow`（`Notice` 不可变快照，`Seq` 单调；每窗按 `Seq` 至多显示一次；5 秒超时、可关闭、悬停或聚焦关闭按钮时暂停；`WindowID` 非空只送匹配浏览窗，空则送所有窗；新窗不回放旧通知，仅启动时的首个窗口回放启动告警）。断线 +「重连」、连接失败 +「重试」、仍需处理的操作错误 → 顶部 `Banner`（不自动消失）。配置损坏、凭据 / 主机密钥 / 偏好保存失败、复制路径、下载完成或取消、预览拒绝与批量汇总都走 `Notice`。
- 断线 / 重连 / 退出：取消全部预检与批次、取消下载与上传（含清空上传队列与覆盖确认）、取消拖出暂存并清空其索引、关闭全部查看窗（停播放器、撤销 token）、关闭全部 Shell 与终端窗口、清空标签目录状态；重连后各标签按 `lastPath`（默认家目录）恢复，不重放下载/上传、不重开查看窗或 Shell。统一内部入口 `teardownSession(shutdown)` 收敛 beginConnect/failConnect/Disconnect/handleTransportError/Shutdown 的清理顺序：先作废预览、取消 connCtx、停止活动工作/上传/下载/查看窗/Shell/缩略图运行时，再关闭会话；非 Shutdown 路径异步 Close 并纳入后台计数，Shutdown 路径提前关 stream、无信号变体清理、同步关主会话、等待后台（含迟到连接关闭与异步 Close，最多 3 秒）后清理拖出暂存；后台连接在 dispatch 前检查 `ctx.Err()` 立即关闭迟到会话。所有目录窗口地位相同，没有主窗口：关闭任一目录窗只取消该窗标签的工作并移除该窗，不关闭共享会话、其他目录窗、全局下载或已打开的预览窗。任意目录窗（包括启动窗）失去最后一个标签或被拖出最后一个标签时关闭该空窗，不自动补标签。仅最后一个目录窗口关闭时调用 `Shutdown()`（幂等），同时关闭全部预览窗、Shell 窗口并释放连接；不留无窗口进程。旧单标签兼容指针随关闭/拖出回退到存活标签；后台调度必须交给存活窗口，表格布局保存和通知接收不得依赖启动窗；关闭窗口会拒绝该窗未决的 `UploadPrompt`。
- 标签右键菜单（`tab_menu.go`）：菜单固定为「复制标签页／在新窗口打开／独立窗口打开／关闭其他标签页／关闭左侧标签页／关闭右侧标签页」，所有动作以右键的标签为目标，不要求它是当前标签，右键本身不切换活动标签。复制生成独立副本：就绪态复制路径、已加载列表（只读共享）、历史、选区快照与排序并插在原标签右侧；加载中的标签副本独立发起同路径加载，不能共享取消或结果。新窗口副本不改变源窗口；独立窗口打开移动原标签本身，源窗失去最后标签时按统一空窗规则关闭。批量关闭永远保留目标标签、不关窗口，活动标签被关时改选目标；关闭的每个标签仍走独立 `close()` 取消工作，兼容指针失效时回退到存活标签。复制到新窗口不得新建连接。
- 表格：`ui.Table` 虚拟化；列 ID 固定 `name / modified / type / size`；文件夹始终排在文件之前（升序降序都是）；列宽 / 顺序存 `table_columns`；选中存完整路径（`ui.Set[string]`）。隐藏文件默认不显示，开关关闭时从所有标签选中集合剔除。
- 列表缩略图不得改变表格布局、列宽、38 DIP 行高、排序、选择、右键菜单、复制路径、下载、双击/Enter 预览与无障碍行标签；图片槽位固定 22×22 DIP（原图标 19 DIP 居中于同槽），行标签仍是文件名，缩略图装饰 `AccessHidden(true)`。
- 大图标视图（`internal/ui/shell_filegrid.go`）：`BrowserTab.ViewMode` 默认 `ViewList`、`BrowserTab` 复制时继承但不跨标签/重启共享；`ui.GridView` 用 `e.Path` 作稳定键、共享 `tab.Selected`/`tab.SortOrder`（经排序 memo）/`tab.ActivateEntry`，仅挂载视口内单元格并注册/清理缩略图可见项。网格常量 `CellSize(140,180)`、`slot 124`、图标 96、间距 10；单元格只含视觉槽与 `Text` 名称（最多两行、居中、`BreakAll`、`MaxLines(2)`、`TextAlign(Center)`），不渲染列头、修改时间、类型或大小。普通文件的视觉槽与名称是拖出句柄（`DragDataFrom` 仅挂这两处，复用 `fileDragController`，手势/提示/取消语义不变）；目录/符号链接/缩略图失败/helper 未启用时用 `fileVisual` 大图标回退。右键单元格菜单以该 entry 为目标，网格/空白区域用 `nil` 目标菜单；切回列表不得改变 `TableLayout`、行高或排序。
- **目录切片只读借用**：`FilterHidden(entries, showHidden)` 不修改输入；`showHidden` 为真或没有任何隐藏项时直接返回输入切片本身，调用方与下游必须把结果当只读，禁止原地改写；确实过滤掉隐藏项才分配新切片。`allEntries` 与 `Entries` 可共享底层数组；`SortEntries` 必须复制输出，不得对输入原地排序。
- **排序与选区所有权**：`compareFoldedASCII` 逐字节零分配比较（仅折叠 ASCII `A-Z`，再按原始字符串决胜负）；`type` 列预计算一次 `EntryTypeLabel` 并稳定排序索引后物化输出（`EntryTypeLabel` 自身仍分配字符串）。`SyncSelection(keys)` 接管调用方移交的切片所有权：原地 `slices.Sort` 并直接作为 `lastSelection`（相等时也接管新切片以释放旧快照）；调用后调用方不得再使用/修改该切片。公共入口 `App.SelectionChanged(keys)` 必须先复制调用方切片。UI 选区 watch 直接把 `tab.Selected.Keys()`（每轮新切片）交给 `SyncSelection`，不要加 `slices.Equal` 比较器；仅计数用 `Selected.Len()`，恰好 1 项时用 `PeekKeys()[0]`，不要为计数/单键回退全量 `Keys()` 复制。
- 地址栏：`Enter` 提交；`Esc` 或失焦退出编辑并恢复面包屑，不提交、不导航、不刷新、不改历史；非法路径保留输入并显示行内错误，不破坏当前已加载目录。点击编辑事件只挂在面包屑分支（空白区可进入编辑），编辑态的地址栏外层内边距点击不得重置草稿。浏览窗注册 `Ctrl+T/W`、`Ctrl+L` 以及工具栏提示的 `Alt+←/→/↑`、`F5`（仅已连接且活动标签有效时触发）。已保存连接侧栏点击通过 `connectionUI.openProfile` 打开管理框并加载该草稿；连接中/已连接时禁用并提示先断开。切标签不重建侧栏（保持滚动与元素身份）。
- Quick Access：`quick_access[profileID]` 正规化为绝对 POSIX 路径（`path.Clean`、去重保序）；未连接禁用且不改配置；断开 / 连接失败后保留最后显示连接的固定项但禁用；删除连接时同一次保存移除其固定项；保存失败保留内存状态并警告。

## 内存优化：已实施、实测与明确跳过

基线审计是历史文件 `docs/MEMORY_OPTIMIZATION_REPORT.md`（基于 `b3b9f07`，不随实现更新，不是规范）；实际实现以本节与代码为准。后续不要重做已跳过项或回退已落地约束。

### 本轮已实施（`d98fe5b..a6d4be9`）

- **Markdown 源码懒建**（`d98fe5b`）：见预览规则，默认预览不建 editor 源码 State，首次切源码才建并复用；保留原始 `PreviewModel.Text`。
- **图片后台位图 + 显示降采样**（`e1a1b78`）：`DecodeImage` 的 64 MiB / 单边 16384 / 1 亿像素上限与首帧语义不变；`runPreviewTask` 后台完成解码→`DownscaleImage(..., 4096)`（仅超边时 `ApproxBiLinear` 到紧致零原点预乘 RGBA）→`ui.NewBitmap`；`finish` 只在 UI 线程发布已备位图与原始宽高。长期常驻显著降低，但瞬时峰值可能升高（全尺寸解码图 + 缩小 RGBA + ≤64 MiB 文件 `buf` 短暂共存）。
- **图片整读分块**（`7f5d556`）：`readAtFullChunk = 4 MiB`；`readAtFull` 每次 `ReadAt` 最多请求 4 MiB，使 sftpfs 每次按 `len(p)` 分配的 scratch 峰值从 ≤64 MiB 降到 ≤4 MiB。文件 `buf` 仍为完整大小；不改 EOF/短读/零进度/wrapped `io.EOF` 语义，分块间检查 ctx。**不做** scratch 复用、`sync.Pool` 或流式解码。
- **文本单内容缓冲**（`7ddeec1`）：`ReadText` 先付 ≤8 KiB 嗅探缓冲，确认文本后才一次分配精确内容缓冲并续读；`BytesRead` 修复前记录；合法 UTF-8 不调用 `ToValidUTF8`；`string(buf)` 标准拷贝，**无 `unsafe`、无 Pool**。
- **预览并发 2 槽 + gate/epoch**（`f35453c` + `a6d4be9`）：见生命周期两条；`a6d4be9` 补上批量取消前先失效 gate/epoch、取槽后复核的“先关闸再取消”顺序，修复排队兄弟在槽释放窗口漏跑 I/O。
- **目录过滤/排序/选区**（`54745bd`）：见生命周期切片借用与排序/选区所有权两条；**不做**名字折叠键表、`SortEntries` 输出复用或 Table memo 变更。

### 实测收益与验证范围（独立复测）

- `ReadText` 合法 256 KiB：约 **1032 KiB/op、8 allocs → 约 520 KiB/op、3 allocs**；含 NUL 的 256 KiB 二进制：约 **264 KiB/op → 8 KiB/op**（只付嗅探缓冲）；非法 UTF-8 仍需替换副本，分配明显高于合法路径。
- 批量并发预览峰值内存独立实测**下降约 20%–60%**（随文件混合、常驻基线等浮动；最坏并发倍数由 N 降为 K=2，不等于整机峰值同比例下降）。排队任务失效后零 `Open`/读取。
- 大图显示常驻显著下降（如 1 亿像素 RGBA 解码图约 381.5 MiB，4096 显示位图上限约 64 MiB，按宽高比更小）；**瞬时峰值可能升高**（仍完整解码，且缩小瞬间同时持有解码图与缩小 RGBA）。以上为 Go 堆口径，不含 GPU 纹理、驱动与 MyGo levels；`ui.Tester` 的 HeapAlloc 不可靠，未做真实 GUI/GPU pprof。
- 早期内存优化的桌面冒烟与压力实测记录为历史基线（`54745bd`/`a6d4be9`）；本轮验证见下文。

### 明确跳过（不要重做）

- **P1-1 原案（删 Markdown 原文 / 病态文档降级 / 可取消解析）**：源码切换需要原始 `p.Text`，不删原文；降级会改变渲染语义与质量且无批准阈值；MyGo `ParseMarkdown` 纯函数无 context、不改上游；只做源码 State 懒建，解析仍在后台预览槽内。
- **P1-2 的 scratch 复用 / `sync.Pool` / 流式图片解码**：4 MiB 分块已封顶每次 scratch；复用或池化会与取消后在途 worker 的缓冲所有权冲突并留存内存；流式解码会改动格式/上限校验路径与首帧语义，成本高。保持“每次 scratch 分配 + 分块”，不要用关闭共享 Client 换内存。
- **P0-2 其余方案（流式解码、`ReleasePixels`、动态视口重缩放、下调上限/全局像素预算）**：解码上限与显示质量边界不变；`ui.NewBitmap` 只弱引用源图，`ReleasePixels` 无可靠重建源；动态视口/GPU 层未实测且会改变缩放体验；只做 4096 显示降采样 + 后台准备 + 2 槽并发。
- **P2-1 其余（名字折叠键表 / 排序输出复用 / Table memo 改动）**：`compareFoldedASCII` 已零分配比较，预存键表反而增加整份键切片；复用输出会与 UI memo/信号共享可变切片，生命周期和同步风险大；不修改锁定 MyGo 的 Table memo。`type` 标签预计算已消除重复计算，但 `EntryTypeLabel` 自身字符串分配保留。
- **P2-2 大目录 List 取消后的 worker / 页内副本**：worker 用后台 ctx 跑完 `ReadDirContext` 是为了让 OPENDIR 句柄正常收尾，不中断共享会话；大目录结果在取消后只保留到 worker 退出，规模有界；不引入 Interrupt/关闭共享 Client，未来若做并发 List 上限须与统一调度一起设计。
- **P2-3 通知/Toast、Quick Access、日志、剪贴板**：MyGo toast 最多显示 3 条；悬停暂停期间累积项很小且由用户行为驱动；Quick Access/Notice/日志/剪贴板不保留在应用内或只留最新一条；无需软上限、池化或缓存。
- **P2-4 查看窗/标签释放与 `windowManagers` 残留**：正常窗口关闭、断线、Shutdown 路径的 token、取消、map 清理已核对；最后一个目录窗清理时删除包级 manager 条目，绕过窗口清理直接 `App.Shutdown()` 的嵌入/测试路径仍可能留下很小的条目，优先级低。不要加“最近关闭/内容缓存”或全局保留 `BrowserTab`。
- **P2-5 纯文本 256 KiB UI layout 分段虚拟化**：单 `mgo.Text` 的 layout 成本未实测、收益不确定，且会牵动选择/复制/滚动；须先用真实 GUI pprof 证实再做。
- **其他不做**：最近关闭/LRU、全局内容/解析/缩略图缓存、256 KiB 级 Pool、arena、降低 256 KiB 文本上限来代替优化；不要为内存理由放松任何只读/取消隔离不变量。

## SFTP 读取粒度与预读（本轮）

参数与约束见上文「只读与安全」的视频流/下载两条。实测记录见
`docs/SFTP_PREFETCH_BENCHMARK.md`（基准代码 `internal/remote/sftpfs/wan_bench_test.go`，
只随 `-bench` 运行，不参与默认测试）。

- 100 ms RTT 下（8 MiB 文件）：下载稳态 19.1 / 41.8 / 48.9 Mbps（20/50/100 Mbps 链路），
  基线约 4.1 / 4.6 / 4.8 Mbps；视频流 17.9 / 38.3 / 61.2 Mbps，基线约 2.3 / 2.5 / 2.6 Mbps；
  均 ≥4 倍基线。首字节与基线基本持平（下载 209–230 ms、视频流 207–221 ms）。
- 单路内存上限：下载缓冲 1 MiB（2 x 512 KiB），视频流预读缓冲 2 MiB；全局并发视频预读
  预算 16 MiB，超出降级 32 KiB 基线直读。2 MiB 文件对比基线峰值堆 +0.85 MiB（下载）/
  +2 MiB（视频流），分配次数下降约 8%–20%。峰值堆含同进程测试服务器/代理与 GC 节奏，
  只作相对参考。
- 上限：`pkg/sftp` 默认 32 KiB 包、单文件最多 64 个并发请求（每 RTT 最多 2 MiB），
  200 ms + 100 Mbps 高带宽点达不到线速（实测约 30–40 Mbps，仍远高于基线）；
  不通过关闭共享 Client、整文件读入内存或改依赖换吞吐。
- 测试：`internal/app/download_prefetch_test.go`（大块/初始块/流水线两路在途/短读/
  零进度/wrapped EOF/进度单调）、`internal/stream/prefetch_test.go`（Range span 解析、
  Seek 丢弃、段截断、预算与并发上限、wrapped EOF/零进度/短读通知、HEAD、多段乱序）、
  `internal/stream/stream_test.go` 已更新为有界预读断言（保留“读取有界”）。

## 技术栈与命令

- Go `1.27.3+`，module `linux-file-look`。**MyGo 锁定 `v1.0.0-beta.15`**（`go.mod` 的 require 与 tool），不要擅自升级或 `go get -u`。只用原生 `ui` 包（不用 Web 前端 / Bun / WebView2）。其他依赖仅 `golang.org/x/crypto/ssh`、`github.com/pkg/sftp`、`golang.org/x/image`（webp / bmp）。
- 改 MyGo 相关内容前先读固定版本指导：`go tool mygo skills`、`go tool mygo skills get maintenance`；模块源码路径：`go list -m -f '{{.Dir}}' github.com/egoist/mygo`。不修改 MyGo 源码；框架限制用简单绕法并在回复里说明。
- 常用命令（PowerShell）：

```powershell
.\build.ps1                            # 统一构建：Rust amd64+arm64 → 内嵌清单 → MyGo exe + 安装包
.\build.cmd                            # 同上，可从 cmd / 双击运行

$env:GOTOOLCHAIN='go1.27.3'
$env:GOPROXY='https://goproxy.cn,direct'
$env:GOSUMDB='sum.golang.google.cn'

go test -count=1 ./... -timeout 240s   # 全量测试
go vet ./...
go tool mygo vet ./...                 # 信号 / 所有权静态检查，必须零告警
go build ./...
go tool mygo dev                       # 运行调试
go tool mygo build .                   # 仅 Go/MyGo 生产构建 → build/windows-amd64/（重建前先退出运行中的 exe）
```

- 统一构建入口为仓库根 `build.ps1`（及 `build.cmd` 包装）：先调用 `helper/build.ps1` 离线编译两个 Linux musl helper、复制二进制并生成 `internal/thumbhelper/assets/manifest.json`，再执行 `go tool mygo build .` 生成 `build/windows-amd64/Linux File Look.exe` 与 `linux-file-look-setup-0.1.0-amd64.exe`。脚本默认把 Go 缓存、Go/MyGo 临时目录放在工作区内（`.gocache`/`.gotmp`，已忽略），避免系统 TEMP 权限导致 MyGo staging 失败；`-SkipInstaller` 或额外 MyGo 参数可透传。
- 可选 Rust helper（独立 crate `helper/`，不链接 MyGo、不使用 FFI）固定工具链 `1.98.1` 与 `Cargo.lock`，目标 `x86_64-unknown-linux-musl`、`aarch64-unknown-linux-musl`；依赖随仓库 vendor/离线缓存，构建不联网。`helper/scripts/rust-env.ps1` 会优先选择同时装有 rustc 1.98.1 与两个 musl target 的已安装 toolchain（本机为 `stable-x86_64-pc-windows-msvc`；仅名为 `1.98.1-*` 但没装 musl target 的 toolchain 会被跳过；预置 `RUSTUP_TOOLCHAIN` 在 `-RequireMuslTargets` 下同样要经过校验）。常用：`pwsh ./helper/test.ps1`（等价 `cd helper; cargo test --offline --locked`）；只构建 helper：`pwsh ./helper/build.ps1`。helper 协议契约见 `docs/THUMBNAIL_HELPER_PROTOCOL.md`。
- vendor 可复现性：`.gitattributes` 统一仓库文本为 LF（`* text=auto eol=lf`，`.cmd`/`.bat` 保持 CRLF，二进制与 `helper/vendor/**` 标记为不转换）；`.cargo-checksum.json` 与 `.gitignore` 已调整/补齐，使 `color_quant` 的隐藏元数据、`Cargo.lock` 及 `generic-array` 的 LF 校验都可随仓库提交；根 `build.ps1` 在编译前会把 vendor 文本文件按字节临时归一为 LF（兼容旧工作区 CRLF 检出），并把原字节备份到 `.gotmp`，在 `finally` 中还原，不污染工作区。不要重新引入被 crate `.gitignore` 隐藏的缺文件。
- CI（`.github/workflows/ci.yml`）：Ubuntu 跑 `cargo test --offline --locked` 与 `go test -race`（`thumbhelper`、`remote/...`、`stream`、`preview`、`config`，含 Linux `TestEmbeddedHelperLinux`）；Windows 安装 `mingw-w64` GCC 后跑 `go test -race ./...`、`go vet ./...`、`go tool mygo vet ./...`、helper 测试和 `.\build.ps1 -SkipInstaller`。本机没有可用 C 编译器/Linux 环境时仍须如实说明未在本地跑 `-race` 与 Linux 实机测试，CI 是补足这两条防线的入口。

- `automation_e2e.go` 仅在 `-tags e2e` 时编译（引入 MyGo automation 插件），产品构建不含。
- 本机验收夹具 `tools/testsftp`：只监听 `127.0.0.1:18022`、只读、账号 `viewer / viewer-pass`；构建 `go build -o .mygo\testsftp\testsftp.exe .\tools\testsftp`，初始化 `.\.mygo\testsftp\testsftp.exe -init-fixtures`，再 `-addr 127.0.0.1:18022 -root "$env:TEMP\lfl-e2e\root" -host-key-file "$env:TEMP\lfl-e2e\host_key"`；`-authorized-key` 启用公钥认证。细节见 `tools/testsftp/README.md`。

## 代码地图（依赖单向）

```text
main.go                入口；MyGo 生命周期、启动时首个同级浏览窗（StateKey "main" 仅记忆其几何与状态，不赋予主窗特权）、生产适配器 mygoSecrets / sftpConnector、app.log（5 MiB 单文件轮转为 app.log.1；PathLogs 失败降级 stderr）
internal/config/       Config / Connection 模型、Normalize / Validate、default_connection_id、quick_access 规范化、原子写、损坏备份降级
internal/remote/       Entry、只读 FS / Reader 接口、可选 UploadFS / Writer 接口、可选 ShellFS / ShellConn 交互式终端接口、ErrorKind 分类与 Friendly 中文映射（不依赖 UI）
internal/remote/sftpfs 密码 / OpenSSH 私钥（含口令）认证、严格 known_hosts、取消安全的 Client / fileReader；
                       upload.go 的 MkdirAll / Create(fileWriter 取消隔离 + closeDone 真实错误) / Remove / Lstat / RenameNoReplace / Replace / Rename（仅拖入上传使用）；shell.go 在主连接上开独立 SSH PTY session channel、固定 cd+login shell 命令与单引号转义、Resize 与取消隔离；私钥读取上限 1 MiB 并清零、List 过滤异常名、30s 应用层 keepalive
internal/preview/      扩展名分类（POSIX '/' 切分、含 .ts 歧义视频扩展名判定）、二进制嗅探、文本前缀截断（ReadText 单内容缓冲，读满上限才 Truncated）、图片限制 / JPEG APP1 EXIF 方向 / DownscaleImage(≤4096 显示)（不依赖 UI）
internal/stream/       127.0.0.1 回环 HTTP Range 服务、多 token 独立撤销（不依赖 UI）；
                       prefetch.go 内容层有界预读 / Range span 截断 / 全局预读预算
internal/thumbhelper/  可选 helper 模块：内嵌 Rust 二进制与 SHA-256 清单（assets/）、协议 v1 编解码、信用流控/取消/迟到帧、
                       伴随 SSH 严格钉定主连接主机公钥、架构探测、私有会话目录部署/O_EXCL/回读/清理、回环 SSH+SFTP+exec 测试夹具
helper/                独立 Rust Linux 静态 helper：协议、只读安全打开与源身份核对、图片安全解码（严格 Limits/PNG 辅助块忽略/GIF 首帧预检/先缩小后方向/可中断读取）、
                       服务端私有缓存（cache.rs 根 + cache/{format,backend_unix,backend_win,store,tests,extra_tests}.rs；键/头/CRC/原子写/并发/LRU/TTL/清空）、单元与集成测试、可复现构建脚本
internal/app/          App 状态机（App 以 session/download/thumbnail/drag/upload/shell/window/preview 子结构体组合状态，UI 线程独占）：连接 / 凭据 / 主机指纹（WindowID 归属）、BrowserWindow / BrowserTab、Viewer / previewProbe / previewBatch、
                       previewSlots(2) / previewGate / previewEpoch、readAtFull(4 MiB 分块)、导航 / 历史 / 排序（零分配比较）/
                       隐藏文件（无过滤只读借用）/ 选区所有权、下载（512 KiB x 2 在途流水线）、Quick Access、Notice 序列；
                       dragout.go 拖出本地暂存（会话临时目录 / 缓存 / ≤2 并发 / 取消与清理 / IsStagedDragPath）；
                       upload.go 拖入上传（后台本地扫描、Lstat 预检与 UploadPrompt、临时名+RenameNoReplace/Replace、覆盖确认、队列/取消/刷新/通知）；
                       shell.go 管显式打开的 ShellSession（后台 OpenShell、迟到/取消校验、SetShellHooks、统一关闭）；
                       connection.go 管连接/凭据/主机指纹、SetDefaultConnection / DefaultConnection / 一次性 AutoConnectDefault、统一 teardownSession；download.go 有 SessionGen/StartDownloadEntryForGen；
                       thumbnails.go 管 opt-in/重新确认、可见行调度(≤2)/去重/取消/迟到丢弃、有界 LRU、helper 失败隔离与缓存统计/清空；
                       ThumbnailStatus 记录远端 hello_ack 返回的 RemoteVersion / RemoteBuildID；只在 UI 线程改信号
internal/ui/           原生视图：Root / browserRoot（根内容列挂拖入放置目标）、标签条与 tab_menu.go 右键菜单、同级目录窗管理 windowManager（清理与调度交接）、工具栏 / 地址栏（快捷键 Alt+←/→/↑、F5）、侧栏（静态创建不随切标签重建；已保存连接用 openProfile 打开草稿）、
                       文件表（DragSelect 滑动框选；选区 watch 接管新 Keys 切片；图标/文件名文字为拖出手柄、名称 Text 用 Shrink(1)；thumbnails.go 22 DIP 占位/缩略图回退）、
                       shell_filegrid.go 大图标虚拟网格（124 DIP 缩略图槽、96 DIP 图标回退、两行居中文件名、同一选区/排序/右键/拖出）、 toolbar 视图双图标切换、右键菜单 / 状态栏（下载与上传卡片）、
                       顶部横幅 / 右下角通知、settings.go 设置对话框（默认连接下拉、helper 开关、显式同意、远端版本/运行状态、缓存用量与清空）、upload.go 覆盖确认对话框与放置处理、
                       filedrag.go 拖出控制器（按 seq 绑定 Done；自拖出不亮上传遮罩；暂存就绪后按鼠标键状态启动原生拖拽；filedrag_windows.go GetAsyncKeyState + SM_SWAPBUTTON）、
                       顶部工具栏不再有“缩略图”“设置”或连接按钮；连接/断开、管理连接…、设置集中在左侧栏底部的固定操作区；启动窗在 dispatcher 就绪后 Post 调用 AutoConnectDefault；
                       独立查看窗 preview_*（preview_language.go 补充脚本语言与识别；preview_text.go 懒建 Markdown 源码编辑器）、
                       shell_terminal.go 独立远程 Shell 窗口（MyGo plugins/terminal + libghostty-vt，Options.Conn 接入 ShellSession；窗口清理只关该 channel）、
                       连接与指纹弹窗（connectionUI 绑定 WindowID/openProfile/close）、theme / icons
tools/testsftp/        本地只读 SFTP 验收夹具（不参与产品逻辑）
CODE_REUSE_REPORT.md、docs/MEMORY_OPTIMIZATION_REPORT.md  历史审计报告（基线较早，未随优化更新，不代表最终实现）；不是规范
```

- `remote`、`remote/sftpfs`、`preview`、`stream`、`config` 不导入 MyGo UI；`internal/ui` 不直接调用 SFTP，只调 `app` 命令与读信号。`internal/ui/shell_terminal.go` 是唯一导入 MyGo `plugins/terminal` 的产品代码；`app` 只持有 `remote.ShellConn`，不接触终端库。
- `internal/thumbhelper` 不导入 `app`/`ui`；`app` 通过 `thumbhelper.Provider/Session` 接口使用它（测试用 fake provider），`main.go` 注入 `thumbhelper.NewProvider()`。UI 只调用 `App` 的缩略图命令/信号，不直接接触 helper 协议或 SSH。
- 真实边界有五个：远程数据源（只读主 SFTP + 拖入上传的 SFTP 写接口 + 显式 Shell session channel + 可选 helper 伴随连接）、预览分类 / 处理、视频流代理、可选缩略图 helper 传输/服务端缓存、MyGo 终端插件。其余用具体、直接的代码，不造通用框架 / 事件总线 / 缓存层 / 插件系统。
- 新增行为放对应层：远程语义进 `remote` / `sftpfs`，分类与限制进 `preview`，流协议进 `stream`，状态机进 `app`，只有视图与交互进 `ui`。
- Shell 使用 MyGo v1.0.0-beta.15 自带的 `plugins/terminal`（Ghostty libghostty-vt）：`go tool mygo build` / `dev` 会自动把平台动态库放进应用资源，普通 `go test`/`go run` 首次加载可从 MyGo 缓存或按清单下载并校验 SHA-256；不修改 MyGo 源码，不自写 VT 解析或 WebView 假终端。

## MyGo v1.0.0-beta.15 要点

- view / 组件函数只运行一次；状态放 `ui.Signal / Store / Memo`；动态结构用 `ui.Show / For / ForStore / Dynamic`；属性传信号、函数或 `ui.Textf` 等绑定，view 主体里直接 `.Get()` 只读一次、不会跟随。
- 信号与元素只在主线程创建 / 写入（view、事件处理器、`ui.Watch` / `Effect` apply）；goroutine 不调用 `ui.Current()`、不 `Set` 信号；先取 `c := ui.Current()` 再 `c.Post(...)`（app 层用 `App.Attach` / `dispatch`）。
- 原生对话框（`mygo.Dialog.Save` 等）从 goroutine 调用，结果 `Post` 回主线程并校验代次；不在事件处理器里同步等待。
- 视频用 `ui/video` + `video.OpenURL(streamURL)`；`*ui.VideoPlayer` 方法只在主线程调用；模型变化、重试、错误、窗口清理、退出时显式 `Pause` / `Close`（视图隐藏不会自动停声）；`PlaybackFailed` 只接受当前查看窗当前 token。Windows 只保证 MP4（H.264 + AAC），其他格式取决于系统 Media Foundation。
- 测试用 `ui.NewTester` 驱动真实 Root / 查看窗 / 通知层（几何、5 秒超时、焦点暂停、像素断言），断言 `Untracked()` 与 `StaticEffects()` 为空；时间用 `Advance`，不 sleep。
- beta.15 把 `ui/markdown.Options.OnLink` 改为 `func(url string) bool`（返回 `false` 才回退内置处理）；本应用的 Markdown 预览仍使用 `richtext.EditorBase` 的 `OnLink func(url string)`，继续在回调内用 `mgo.SafeToOpen` 只放行 http / https / mailto。
- 写 UI 后必跑 `go tool mygo vet ./...`；告警要修，不用 `OwnedWrite` 乱压。

## 数据与配置

- 路径全部走 `mygo.App.Path`：`PathUserData`（`config.json`、`known_hosts`）、`PathDownloads`（保存对话框默认目录）、`PathLogs`（`app.log`）；不硬编码 `%APPDATA%`。
- `config.json`：`schema_version(1)`、`last_connection_id`、可选 `default_connection_id`（`omitempty`，空表示不自动连接；选择已保存连接时立即保存；删除该连接时同次保存清空；悬空 ID 启动时内存中丢弃）、`show_hidden`、`preview_visible`（v0.1 遗留，保留读写但界面不用）、`table_columns`（`ui.TableLayout` JSON 形态）、`quick_access`（`omitempty`）、可选 `thumbnail`（`max_side / source_max_bytes / source_max_pixels / timeout_ms / cache_max_bytes / cache_ttl_hours / jpeg_quality`，全零字段用内置默认，非法值记日志并回退默认）、`connections[]`（`id / name / host / port / username / auth_method("password"|"key") / key_path / start_path / remember_secret`，可选 `thumbnails_enabled` / `thumbnails_build_id` 按连接保存显式 opt-in 与已确认构建）。没有任何秘密字段；helper 连接复用内存中的会话凭据，不另存密码。未设置 `default_connection_id` 时启动不自动连接；设置后启动窗在 dispatcher 安装后自动连接一次。损坏配置备份为 `config.json.corrupt-*`，以默认配置启动并警告。
- 日志记录连接、列目录、打开、预览、下载、拖出暂存与上传（路径/字节数）、Shell 打开/关闭（仅目录与会话 ID）与错误分类；不记密码、口令、私钥内容、token URL、文件内容，也不记录 Shell 输入输出。

## 测试与验证现状

- 自动化基线：`internal/app` 用 fake FS/Connector/Secrets 覆盖连接、凭据、主机指纹、多标签窗口、Quick Access、查看器/批量预检、下载、上传、拖出暂存、缩略图调度、通知与生命周期；`internal/ui` 用 `ui.NewTester` 覆盖交互、布局几何、通知计时、只读编辑器/高亮、Markdown 与源码切换、拖拽/上传/设置/连接管理、列表与大图标视图；`internal/remote/sftpfs` 用真实 `x/crypto/ssh` + `pkg/sftp` 回环测试服务器覆盖认证、known_hosts、取消隔离、wrapped EOF、WAN 基准与可写 VFS 上传；`internal/stream`、`internal/preview`、`internal/config` 覆盖 Range/预读/撤销、文本/图片/分类限制与降级、配置原子写边界；`internal/thumbhelper` 用 fake provider + 独立回环 SSH/SFTP/exec 夹具覆盖协议、信用、取消、部署与清理；`helper/` 的 Rust 单测/集成测试见 `docs/THUMBNAIL_HELPER_PROTOCOL.md`。
- Shell 测试：`internal/remote/sftpfs/shell_test.go` 覆盖 POSIX 单引号转义与固定启动命令；`shell_integration_test.go` 在回环 SSH/SFTP 服务器上覆盖 PTY 请求、目录命令、输入输出、窗口缩放、上下文取消及 SFTP 会话隔离；`internal/app/shell_test.go` 覆盖连接/路径校验、异步登记、失败通知、断开关闭与迟到连接清理；`internal/ui/shell_terminal_test.go` 覆盖目录/空白处菜单目标、文件单元格不显示该项、断开禁用与句柄关闭。
- 2026-12-22 审计修复新增（详见各包测试代码）：`internal/app/thumbnails_audit_test.go`、`internal/app/dragout_windows_test.go`、`internal/remote/upload_test.go`、`main_test.go`、`internal/ui/ui_audit_test.go`、`internal/ui/filedrag_windows_test.go` 等，以及既有测试补强：缩略图配置/迟到会话与 Busy 恢复、连接目标切换凭据隔离/WindowID、上传原子替换与 Lstat/TOCTOU/Junction/暂存过滤、拖出跨代隔离/8.3 路径/保留名、下载代次与子读取收敛、查看窗 Retry 刷新大小、Shutdown/teardown 压力、流预读 span 尾块、图片八向 EXIF、文本缩小不误报截断、配置 rename 故障注入、日志轮转降级、批处理 token 精确区间、侧栏连接草稿/下载单飞/导航快捷键/拖拽乱序 Done/设置焦点保持等。
- 本机（Windows x64）实测通过：`go test -count=1 ./... -timeout 300s`、`go vet ./...`、`go tool mygo vet ./...`、`go build ./...`、`pwsh ./helper/test.ps1`（`cargo test --offline --locked`：43 lib + 3 bin + 11 integration）、`cargo check --offline --locked --target {x86_64,aarch64}-unknown-linux-musl --all-targets`、`pwsh ./build.ps1 -SkipInstaller`（产出可执行文件与安装包）；vendor CRLF 归一/还原另用探针实测字节保持。
- 验证边界：本机为 Windows，无可用 C 编译器、无 WSL/Docker Linux 发行版，**未在本地运行 `go test -race` 或 Linux 实机/容器中的 `TestEmbeddedHelperLinux`**；Linux musl Rust 测试仅通过 `cargo check --all-targets` 类型检查并交叉构建二进制，真实 unix 运行时路径与重建后二进制在 Linux 主机执行由 `.github/workflows/ci.yml` 的 Ubuntu job 与后续实机验收覆盖。未实机验证真实桌面 OLE 拖入/拖出、真实远程 Linux/WAN 全流程、真实 MP4/系统解码器、保存对话框与跨客户端缓存复用；不得宣称已验证。真实桌面冒烟历史基线为 `54745bd`，本轮改动以 `ui.Tester`/确定性测试与离线构建验证为主。
- 提交约定：除非用户明确要求，不执行 git commit / push；本轮用户已明确要求在合适时提交，因此审计修复收口后统一提交，不推送远端。

## 2026-12-22 代码审计修复落地摘要

- Rust helper：P0-1 独立目录 fd 枚举、P0-2 移除 WebP orientation/EXIF 读取、P1-16 严格解码 Limits/PNG 辅助块忽略/GIF 首帧预检/单缓冲所有权/先缩放后方向、P1-17 小信用分片、P2-2 非零退出精确自清理、P2-3/P2-15/P2-16/P3-13 缓存维护与安全/瞬态错误/TTL=0/全量索引、P2-4/P2-17 可中断读取与有限关闭/无 panic 日志路径、P3-12 source 安全打开、P1-18/P2-18/P3-14 脚本与 ELF/清单/max_side 约束；`cache.rs` 拆为 `cache/{format,backend_unix,backend_win,store,tests,extra_tests}.rs` 并重建两架构内嵌资产与 manifest。
- Go 应用与协议：P0-3/P0-4/P1-1/P1-12/P2-10 缩略图运行时；P1-4 客户端取消/异步信用、P2-2 transport 关闭顺序、P2-8 私钥上限清零、P2-9 超长路径/握手退出、P3-8；P1-5/P1-6/P1-10/P1-11 上传/文件句柄/Lstat/替换策略；P1-7/P1-8/P1-9/P1-13/P1-14/P2-6/P2-7/P2-11/P2-12/P3-4/P3-10 连接/拖出/下载/查看窗/导航/Shutdown；统一 `teardownSession`，App 状态按 `sessionRuntime/downloadRuntime/thumbnailRuntime/dragRuntime/uploadRuntime/windowRuntime/previewRuntime` 子结构体组合。
- 平台与 UI：P2-1 预读 span 尾块、P2-5 主预览 JPEG EXIF、P2-12 ReadText 截断边界、P3-5/P3-6/P3-7/P3-10 配置与日志；P1-2/P1-3/P1-13~P1-15/P2-13/P2-14/P3-1~P3-3/P3-9/P3-11：侧栏已保存连接草稿、批处理精确 token、保存框单飞/代次、窗口级指纹框、导航快捷键、自拖出遮罩/seq Done/左右手鼠标、全屏所属窗/密钥选择防重入/地址栏点击/副屏负坐标/窗口生命周期/设置细粒度绑定、0 字节/批次序号/定时器/图标映射；侧栏移出活动标签动态子树保持实例。
- 工程体系：`.github/workflows/ci.yml` 双平台 CI（Ubuntu Rust 测试 + Go race + Linux helper 集成；Windows MinGW GCC + Go race + vet/mygo vet + helper 测试 + 离线统一构建）；根 `build.ps1` 工作区内 staging 与 vendor CRLF 备份还原（Low-integrity 沙箱必要回退）、统一 `.gitattributes` 行尾规则、清理 `mygo.json` 移动端字段、更新协议/构建文档与审计报告收口记录。


## 文档约定

- `README.md` 只给零基础用户：是什么、怎么装、怎么连、怎么用、快捷键、常见问题；不写架构、代码结构、构建 / 测试 / 验收记录、内部字段。
- 工程信息只维护在本文件；不要重新创建 `BUILD_SPEC.md` 或类似的长篇实现规格。

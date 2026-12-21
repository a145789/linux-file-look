# AGENTS.md — Linux File Look 开发指南

本文件是仓库内 AI/开发者的工程约定。`BUILD_SPEC.md` 已删除，不再恢复；`README.md` 只写给最终用户（小白），工程信息只维护在这里。

## 项目是什么

Windows x64 原生桌面小工具（MyGo 原生 UI，无 WebView）：通过 SSH/SFTP **只读**浏览 Linux 主机文件。

- 唯一活动连接；多浏览窗口 / 标签页共享同一连接；标签可重排、拖出为独立浏览窗；目录可在新浏览窗打开。
- 预览在独立只读查看窗：文本 / 代码（行号、软折行、语法高亮）、Markdown（默认只读富文本，可切源码、带行号与高亮）、图片、视频；同一路径只开一个查看窗，再次激活只聚焦。
- 其他：Quick Access（按连接固定目录）、单文件下载到本地、复制远程路径、右下角被动通知与顶部横幅。
- 明确不做：任何远程写操作（上传 / 删除 / 重命名 / 编辑保存 / 新建）、远程命令或终端；文件搜索、缩略图、多连接并发、分栏、文件夹或批量下载、断点续传、PDF / Office / 压缩包 / 十六进制预览、插件、缓存层、自动更新、多语言、自定义主题、托盘 / 开机启动 / 系统右键集成、SSH config / agent / ProxyJump / 端口转发 / 键盘交互认证、非 Windows x64 平台。不要为“顺手”加需求。

## 硬性不变量（改动必须保持）

**只读与安全**

- 远程层只实现读：`RealPath / List(ReadDir) / Stat / Open(只读) / Close`。不得导入或调用任何 SFTP 写 API，不执行远程命令，不把远程路径拼进 shell。远程路径一律用 `path`（POSIX），禁止 `filepath`。
- 主机密钥必须严格校验：应用自有 `known_hosts`；首次未知主机需用户确认（显示 `host:port`、算法、SHA-256 指纹）；不一致 / 吊销直接拒绝连接；严禁 `InsecureIgnoreHostKey` 或任何跳过开关。首次信任写入失败仍可完成本次连接，但必须警告“下次会再次询问”。
- 秘密（密码、私钥口令、私钥内容）绝不写入 `config.json`、日志、错误文本或 URL；走 `mygo.Secrets`（Windows 凭据管理器），固定键 `conn/<id>/password`、`conn/<id>/key_passphrase`。保存失败只发警告，不阻断本次连接。
- 视频流服务（`internal/stream`）只监听 `127.0.0.1:0`；每个查看窗一个独立随机 token（≥24 字节 `crypto/rand`，base64 URL-safe 无填充，32 字符），URL 形如 `/v/<token>`，不含远程路径；多 token 并存，`Revoke(id)` 只撤销自己，`RevokeAll/Close` 撤销全部；未知或已撤销 token 返回 404；仅接受 GET / HEAD；Range 由 `http.ServeContent` 承担（200 / 206 / 416 / HEAD）；每个 HTTP 请求独立 Open 一个只读句柄，不落盘、不整片读入内存；撤销或客户端断开时取消在途请求并关闭句柄。
- 下载：仅单个普通文件；先写 `<目标>.part`，校验写入字节数后原子重命名；取消 / 失败清理 `.part` 且不破坏原目标；全局同时只允许一个下载任务；取消 / 断线 / 退出都要清理。
- Markdown 预览：只有 `http / https / mailto` 链接经 `SafeToOpen` 交给系统打开；解析时把 `javascript: / vbscript: / data:` 剔除为文本；不加载内嵌图片或任何外部资源，不执行 HTML / 脚本；源码视图里的链接只是文本。

**预览规则**

- 单击只选择，不读取；双击 / Enter / 右键预览才打开查看窗。`requestPreview` 是所有入口（激活、`OpenViewer`、批量预览）共享的唯一策略。
- 分类按最后一个扩展名（不区分大小写；仅有一个前导点的隐藏文件如 `.md` 不算有扩展名）：已知二进制集合 → `KindOther`；图片 `.jpg .jpeg .png .gif .webp .bmp`；视频 `.mp4 .m4v .mov .mkv .webm .avi .ts .m2ts`；其余为文本候选。Markdown 扩展名：`.md .markdown .mdown .mkd .mkdn`。
- 文本候选先做单次后台预检（同一路径并发请求合并，不重读）：最多读前 `256 KiB`，先嗅探前 `8 KiB`；含 NUL 或非法 UTF-8 字节比例 >10% 判为二进制 → 丢弃结果、不建窗、不注册。单个激活只发定向 `NoticeInfo`「不支持预览此类型」；批量只计入跳过数。空文件与读取错误仍建可重试查看窗并复用预检结果。超过 256 KiB 明确提示截断。
- 多选批量预览：N 计所选普通文件（含已知二进制，不含目录 / 符号链接）；全部探测与打开结算后，仅当跳过数 K>0 时在发起标签当前浏览窗发一条汇总通知；标签关闭 / 断线 / 取消时不发通知、不建迟到查看窗。
- 图片上限：远程大小 64 MiB、单边 16384 px、总像素约 1 亿（解码前用 `DecodeConfig` 拒绝超限声明）；GIF 只显示首帧；损坏 / 超限给错误说明与下载入口，不崩溃。
- 文本 / 代码视图用 MyGo 只读 `ui/editor`（`ReadOnly`、`SoftWrap`、`LineNumbersOn`，关闭折叠 / 当前行 / 自动闭合 / 光标等编辑装饰）；行号由 gutter 绘制，不进入复制文本。语言识别入口是 `preview_language.go` 的 `previewSourceLanguage`：先用 `editor.LanguageForText`（文件名 / 扩展名 / shebang），识别不到再映射预览补充的名字（`.jsonl/.ndjson/.geojson→JSON`、`.es6→JavaScript`、`.phtml→PHP`、`.ru→Ruby`、额外 shell 启动文件、`Dockerfile.*`/`Containerfile.*`、`Makefile.*`、`cpanfile`、`bun` shebang→JavaScript 等；`.json5/.jsonc`、`.bashrc`、`.envrc` 已由 MyGo 内置识别），并使用 MyGo 没有的脚本/配置语言：PowerShell（`.ps1/.psm1/.psd1`，`pwsh/powershell`）、Windows 批处理（`.bat/.cmd`，自写逐行 tokenizer：`::`/`REM` 注释、`%var%`/`!var!`、标签、关键字、字符串）、Perl（`.pl/.pm`，`perl`）、AWK（`.awk`，`awk/gawk/mawk/nawk`）、dotenv（`.env`、`.env.*`、`*.env`）；均为纯着色定义，不执行也不改文本，MyGo 内置语言优先。预览主题在 MyGo 默认配色上给 `TokenVariable` 加深/浅色强调色（shell、PowerShell、批处理、Perl 的变量可见）。识别不到只显示行号。Markdown 非空且已解析时顶部显示「预览 / 源码」分段（默认预览；切换不重读、不改 `PreviewModel`；新模型 / 重试重置为预览；源码侧强制 Markdown）。

**生命周期、线程与取消**

- MyGo 原生 UI 是 1.0 模型：信号只能在主线程写（事件处理器、`ui.Watch` apply 等）；后台结果经 `Post` / `App.dispatch` 回主线程。所有异步结果必须校验 `!closed && gen == App.gen && req/seq 匹配 && Phase == Connected`，过期或取消的结果静默丢弃；取消不显示成用户错误。
- 每个标签、查看窗、文本预检、批量预览、下载、符号链接解析都有独立取消与请求序号；新请求取消旧请求。
- 取消隔离（`sftpfs`）：单个操作取消绝不关闭共享 SSH/SFTP 客户端。无 context 的 `pkg/sftp` 阻塞调用放 worker goroutine，`ctx.Done()` 时立即返回 `KindCanceled` 并丢弃迟到结果（迟到 `Open` 句柄异步关闭）；`List` 在 worker 内用后台 ctx 让 worker 自行收尾；reader 的取消 / `Close` 只标记自身并让阻塞的 `ReadAt` 返回取消，在途读取退出后异步 CLOSE 自己的句柄。只有显式断开、退出或真实传输丢失才 `Client.Close` 并归类 `KindDisconnected`。
- 错误分类：只有**裸露的** `io.EOF` 是正常文件结尾；被分类远程错误包装的 `io.EOF` 必须原样传播，不得当 EOF / 截断（`ReadText`、图片整读、`readAtFull`、reader 都遵守）。
- 通知 vs 横幅：被动提示 → `App.Notify` / `notifyWindow`（`Notice` 不可变快照，`Seq` 单调；每窗按 `Seq` 至多显示一次；5 秒超时、可关闭、悬停或聚焦关闭按钮时暂停；`WindowID` 非空只送匹配浏览窗，空则送所有窗；新窗不回放旧通知，主窗回放启动告警）。断线 +「重连」、连接失败 +「重试」、仍需处理的操作错误 → 顶部 `Banner`（不自动消失）。配置损坏、凭据 / 主机密钥 / 偏好保存失败、复制路径、下载完成或取消、预览拒绝与批量汇总都走 `Notice`。
- 断线 / 重连 / 退出：取消全部预检与批次、取消下载、关闭全部查看窗（停播放器、撤销 token）、清空标签目录状态；重连后各标签按 `lastPath`（默认家目录）恢复，不重放下载、不重开查看窗。关闭主窗口关闭所有窗口并 `Shutdown()`（幂等）。主窗口永远至少有一个标签（关闭或拖出最后一个时自动补家目录新标签）；非主浏览窗失去最后一个标签即关闭。
- 表格：`ui.Table` 虚拟化；列 ID 固定 `name / modified / type / size`；文件夹始终排在文件之前（升序降序都是）；列宽 / 顺序存 `table_columns`；选中存完整路径（`ui.Set[string]`）。隐藏文件默认不显示，开关关闭时从所有标签选中集合剔除。
- 地址栏：`Enter` 提交；`Esc` 或失焦退出编辑并恢复面包屑，不提交、不导航、不刷新、不改历史；非法路径保留输入并显示行内错误，不破坏当前已加载目录。
- Quick Access：`quick_access[profileID]` 正规化为绝对 POSIX 路径（`path.Clean`、去重保序）；未连接禁用且不改配置；断开 / 连接失败后保留最后显示连接的固定项但禁用；删除连接时同一次保存移除其固定项；保存失败保留内存状态并警告。

## 技术栈与命令

- Go `1.27.3+`，module `linux-file-look`。**MyGo 锁定 `v1.0.0-beta.14`**（`go.mod` 的 require 与 tool），不要升级或 `go get -u`。只用原生 `ui` 包（不用 Web 前端 / Bun / WebView2）。其他依赖仅 `golang.org/x/crypto/ssh`、`github.com/pkg/sftp`、`golang.org/x/image`（webp / bmp）。
- 改 MyGo 相关内容前先读固定版本指导：`go tool mygo skills`、`go tool mygo skills get maintenance`；模块源码路径：`go list -m -f '{{.Dir}}' github.com/egoist/mygo`。不修改 MyGo 源码；框架限制用简单绕法并在回复里说明。
- 常用命令（PowerShell）：

```powershell
$env:GOTOOLCHAIN='go1.27.3'
$env:GOPROXY='https://goproxy.cn,direct'
$env:GOSUMDB='sum.golang.google.cn'

go test -count=1 ./... -timeout 240s   # 全量测试
go vet ./...
go tool mygo vet ./...                 # 信号 / 所有权静态检查，必须零告警
go build ./...
go tool mygo dev                       # 运行调试
go tool mygo build .                   # 生产构建 → build/windows-amd64/（重建前先退出运行中的 exe）
```

- `automation_e2e.go` 仅在 `-tags e2e` 时编译（引入 MyGo automation 插件），产品构建不含。
- 本机验收夹具 `tools/testsftp`：只监听 `127.0.0.1:18022`、只读、账号 `viewer / viewer-pass`；构建 `go build -o .mygo\testsftp\testsftp.exe .\tools\testsftp`，初始化 `.\.mygo\testsftp\testsftp.exe -init-fixtures`，再 `-addr 127.0.0.1:18022 -root "$env:TEMP\lfl-e2e\root" -host-key-file "$env:TEMP\lfl-e2e\host_key"`；`-authorized-key` 启用公钥认证。细节见 `tools/testsftp/README.md`。

## 代码地图（依赖单向）

```text
main.go                入口；MyGo 生命周期、主窗（StateKey "main"，1280×800，最小 900×560）、生产适配器 mygoSecrets / sftpConnector、app.log
internal/config/       Config / Connection 模型、Normalize / Validate、quick_access 规范化、原子写、损坏备份降级
internal/remote/       Entry、只读 FS / Reader 接口、ErrorKind 分类与 Friendly 中文映射（不依赖 UI）
internal/remote/sftpfs 密码 / OpenSSH 私钥（含口令）认证、严格 known_hosts、取消安全的 Client / fileReader
internal/preview/      扩展名分类、二进制嗅探、文本前缀截断、图片尺寸 / 像素 / 解码限制（不依赖 UI）
internal/stream/       127.0.0.1 回环 HTTP Range 服务、多 token 独立撤销（不依赖 UI）
internal/app/          App 状态机：连接 / 凭据 / 主机指纹、BrowserWindow / BrowserTab、Viewer / previewProbe / previewBatch、
                       导航 / 历史 / 排序 / 隐藏文件、下载、Quick Access、Notice 序列；只在 UI 线程改信号
internal/ui/           原生视图：Root / browserRoot、标签条、窗口管理 windowManager、工具栏 / 地址栏、侧栏、
                       文件表 / 右键菜单 / 状态栏、顶部横幅 / 右下角通知、独立查看窗 preview_*（preview_language.go 补充脚本语言与识别）、
                       连接与指纹弹窗、theme / icons
tools/testsftp/        本地只读 SFTP 验收夹具（不参与产品逻辑）
CODE_REUSE_REPORT.md、docs/MEMORY_OPTIMIZATION_REPORT.md  历史审计报告，不代表已实施；不是规范
```

- `remote`、`remote/sftpfs`、`preview`、`stream`、`config` 不导入 MyGo UI；`internal/ui` 不直接调用 SFTP，只调 `app` 命令与读信号。
- 真实边界只有三个：远程数据源、预览分类 / 处理、视频流代理。其余用具体、直接的代码，不造通用框架 / 事件总线 / 缓存层 / 插件系统。
- 新增行为放对应层：远程语义进 `remote` / `sftpfs`，分类与限制进 `preview`，流协议进 `stream`，状态机进 `app`，只有视图与交互进 `ui`。

## MyGo v1.0.0-beta.14 要点

- view / 组件函数只运行一次；状态放 `ui.Signal / Store / Memo`；动态结构用 `ui.Show / For / ForStore / Dynamic`；属性传信号、函数或 `ui.Textf` 等绑定，view 主体里直接 `.Get()` 只读一次、不会跟随。
- 信号与元素只在主线程创建 / 写入（view、事件处理器、`ui.Watch` / `Effect` apply）；goroutine 不调用 `ui.Current()`、不 `Set` 信号；先取 `c := ui.Current()` 再 `c.Post(...)`（app 层用 `App.Attach` / `dispatch`）。
- 原生对话框（`mygo.Dialog.Save` 等）从 goroutine 调用，结果 `Post` 回主线程并校验代次；不在事件处理器里同步等待。
- 视频用 `ui/video` + `video.OpenURL(streamURL)`；`*ui.VideoPlayer` 方法只在主线程调用；模型变化、重试、错误、窗口清理、退出时显式 `Pause` / `Close`（视图隐藏不会自动停声）；`PlaybackFailed` 只接受当前查看窗当前 token。Windows 只保证 MP4（H.264 + AAC），其他格式取决于系统 Media Foundation。
- 测试用 `ui.NewTester` 驱动真实 Root / 查看窗 / 通知层（几何、5 秒超时、焦点暂停、像素断言），断言 `Untracked()` 与 `StaticEffects()` 为空；时间用 `Advance`，不 sleep。
- 写 UI 后必跑 `go tool mygo vet ./...`；告警要修，不用 `OwnedWrite` 乱压。

## 数据与配置

- 路径全部走 `mygo.App.Path`：`PathUserData`（`config.json`、`known_hosts`）、`PathDownloads`（保存对话框默认目录）、`PathLogs`（`app.log`）；不硬编码 `%APPDATA%`。
- `config.json`：`schema_version(1)`、`last_connection_id`、`show_hidden`、`preview_visible`（v0.1 遗留，保留读写但界面不用）、`table_columns`（`ui.TableLayout` JSON 形态）、`quick_access`（`omitempty`）、`connections[]`（`id / name / host / port / username / auth_method("password"|"key") / key_path / start_path / remember_secret`）。没有任何秘密字段。启动不自动连接；损坏配置备份为 `config.json.corrupt-*`，以默认配置启动并警告。
- 日志记录连接、列目录、打开、预览、下载与错误分类；不记密码、口令、私钥内容、token URL、文件内容。

## 测试与验证现状

- 自动化（不依赖真实服务器）：`internal/app` 用 fake FS / Connector / Secrets 与可控调度覆盖连接、凭据、主机指纹、多标签窗口、Quick Access、查看器与批量预检、下载、通知；`internal/ui` 用 `ui.NewTester` 覆盖交互、布局几何、通知计时、只读编辑器行号 / 折行 / 复制 / 高亮、Markdown 渲染与源码切换，以及 `preview_language_test.go` 的语言识别表（主流、脚本、shebang）、token 种类与真实渲染像素差异（JSON、Shell、JS、Python、Go、Rust、YAML、SQL、HTML/CSS、Ruby、PHP、Lua、PowerShell、批处理、Perl、AWK、dotenv 等与同文本 `.txt` 对比）；`internal/remote/sftpfs` 用真实 `x/crypto/ssh` + `pkg/sftp` 回环测试服务器覆盖认证、known_hosts、取消隔离、wrapped EOF 与跨层 token 集成；`internal/stream` 用 `httptest` + fake `ReaderAt` 覆盖 Range、多 token、撤销；`preview` / `config` 覆盖边界与降级。
- 真实桌面复验（提交 `21e9daf`，隔离 APPDATA + 回环 testsftp）覆盖：指纹确认、密码连接与列表、`+` 紧邻标签及 Ctrl+T/W、Ctrl+L 失焦恢复面包屑、Markdown / 文本 / 图片预览与去重、不支持预览 toast 的 5 秒消失与关闭。预览增强（行号、语法高亮、Markdown 源码切换）由 `ui.Tester` 与人工截图核对覆盖，未在真实桌面重走查。
- 未实机验证，不要宣称已验证：真实 MP4 / 系统解码器与多视频同播、下载保存对话框、真实 OS 符号链接、真实远程 Linux / WAN 链路、真实右键菜单（automation 限制，仅组件测试）、正常退出路径；本机无 C 编译器，`-race` 未跑。改动后重新跑测试并如实报告实测范围。
- 除非用户明确要求，不执行 git commit / push。

## 文档约定

- `README.md` 只给零基础用户：是什么、怎么装、怎么连、怎么用、快捷键、常见问题；不写架构、代码结构、构建 / 测试 / 验收记录、内部字段。
- 工程信息只维护在本文件；不要重新创建 `BUILD_SPEC.md` 或类似的长篇实现规格。

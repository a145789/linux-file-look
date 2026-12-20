# Linux File Look v0.1

一个只读的 Windows 桌面小工具：通过 SSH/SFTP 浏览 Linux 主机上的文件。双击文件（或选中后按 `Enter`）会在**独立只读查看窗**中预览文本、图片或视频，可同时打开多个查看窗；浏览界面支持**标签页**（`+` 新建、`Ctrl+T`），标签也可以**拖出为独立的浏览窗口**。**全程不修改远程文件。**

- 应用名：Linux File Look
- 应用标识：`dev.linuxfilelook.app`
- 版本：`0.1.0`
- 平台：Windows x64
- Go module：`linux-file-look`
- UI 框架：MyGo `v1.0.0-beta.14`（原生 UI，Go 描述）

实现范围按 [BUILD_SPEC.md](BUILD_SPEC.md)：单活动连接、只读浏览、多标签与可拖出的独立浏览窗口、独立预览查看窗（文本/图片/视频）、单个文件下载、复制远程路径；不包含上传、删除、重命名、编辑保存、终端、文件搜索、插件、缓存或自动更新。

## 界面

界面参考 Windows 11 文件资源管理器，同时保留全部只读边界与交互语义：

- 每个浏览窗口顶部是类似 Windows 11 资源管理器的标签条：`+` 新建标签页，关闭按钮/`Ctrl+W` 关闭标签，拖拽重排，拖出窗口即成为新的独立浏览窗口（新窗口同样有标签条）。标签之间各自保留目录、历史、选择与排序。
- 标签条下方是命令栏：图标导航、圆角面包屑地址栏与轻量操作按钮；左侧为「位置 / 已保存的连接」导航窗格，中间是详细信息列表。右侧不再常驻预览栏，列表占满剩余空间。
- 自动跟随系统浅色 / 深色外观，使用 Fluent 风格的表面层级、细分隔线、柔和选中态与清晰焦点环。
- 文件列表使用按类型着色的内嵌矢量图标（文件夹、文本、日志、代码、图片、视频、压缩包、二进制等），保留排序、列宽拖动、多选、隐藏文件与右键菜单。
- 文本、图片和视频各自在独立查看窗中只读呈现：头部有文件身份、只读徽章与下载入口，内容区有加载 / 错误 / 不支持 / 内容状态及视频播控；不会改变远程文件。

## 快速开始

环境要求：Windows x64、Go `1.27.3`（或由 Go 自动下载该工具链）。

```powershell
$env:GOTOOLCHAIN='go1.27.3'
$env:GOPROXY='https://goproxy.cn,direct'
$env:GOSUMDB='sum.golang.google.cn'

go mod download
go test -count=1 ./...
go vet ./...
go tool mygo vet ./...
go tool mygo dev          # 开发运行（实时重载）
go tool mygo build .      # 生产构建与安装包
```

依赖均通过国内 Go 代理 `goproxy.cn`（校验数据库 `sum.golang.google.cn`）下载。`go tool mygo build .` 已实际构建通过，产物位于：

- [Linux File Look.exe](build/windows-amd64/Linux%20File%20Look.exe)
- [linux-file-look-setup-0.1.0-amd64.exe](build/windows-amd64/linux-file-look-setup-0.1.0-amd64.exe)

## 使用说明

1. 启动应用，点击“连接”或“新建连接”。
2. 在“连接管理”中填写主机、端口、用户名，选择“密码”或“私钥文件”认证；私钥可点“浏览…”选择，支持带口令的 OpenSSH 私钥。可选填起始目录（绝对路径或相对家目录），名称留空时使用 `user@host`。
3. 勾选“记住密码/口令”时，凭据保存到 Windows 凭据管理器；不勾选时仅在本次运行的内存中使用。取消勾选并连接会尽力删除该连接以前保存的对应凭据。
4. 首次连接某主机时核对算法与 `SHA256:` 指纹，点击“信任并连接”后写入应用的 `known_hosts`；主机密钥变化或吊销时直接拒绝，没有绕过选项。
5. 连接后主窗口出现标签条并默认进入远程家目录（已通过远端 `RealPath` 规范化）。工具栏提供后退、前进、上一级、刷新、面包屑/可编辑地址栏、隐藏文件开关、下载、连接/断开；每个标签独立维护当前目录、历史与选择。
6. 用标签条右侧的 `+`（或 `Ctrl+T`）新建标签并切换查看；标签关闭按钮或 `Ctrl+W` 关闭当前标签；拖拽标签可重排，**把标签拖出窗口**即生成一个含该标签的独立浏览窗口（原窗口若因此没有标签会自动补一个新标签）。主窗口关闭时所有浏览窗口与查看窗都会一起关闭并释放连接。
7. 选中文件只做选择，不触发任何读取。双击文件或按 `Enter` 会在**独立查看窗口**中打开预览；同一文件再次打开只会聚焦已有查看窗。多选若干可预览文件后，右键「在新窗口预览所选（N 个）」会为每个文件各开一个查看窗（目录、符号链接与已知二进制类型会被跳过）。符号链接先通过 `Stat` 跟随，再决定进入目录或打开查看窗。
8. 查看窗头部提供「下载此文件」；下载只作用于单个普通文件：先写 `<目标>.part`，校验字节数后再原子重命名，不覆盖/截断原目标直到成功。下载完成后显示保存路径；取消或失败会清理 `.part`。应用同时只运行一个下载任务。

常用快捷键：

| 快捷键 | 操作 |
|---|---|
| `Ctrl+L` | 编辑并全选当前远程路径（仅接受 `/` 开头的绝对路径） |
| `Ctrl+T` | 在当前浏览窗口新建标签页 |
| `Ctrl+W` | 关闭当前标签页（主窗口最后一个标签会替换为新标签） |
| `Alt+←` / `Alt+→` / `Alt+↑` | 后退 / 前进 / 上一级 |
| `F5` | 刷新当前目录 |
| `Esc` | 取消地址编辑、关闭弹窗，或退出查看窗的视频全屏 |

## 只读与错误边界

- **远程数据源**（`internal/remote`、`internal/remote/sftpfs`）：仅使用 SFTP 的 RealPath / ReadDir / Stat / Open(只读) / Close；不执行远端命令，不调用任何写文件、改名、删除、上传 API。主机密钥严格通过 `known_hosts` 校验，绝不使用 `InsecureIgnoreHostKey`。
- **预览处理**（`internal/preview`）：文本只读前 256 KiB（先取前 8 KiB 做 NUL/UTF-8 二进制嗅探），非法 UTF-8 字节替换为 `�`，超出明确提示截断；图片限制 64 MiB、单边 16384 像素、总像素 1 亿，并在完整解码前先用 `DecodeConfig` 拒绝超限声明；支持 JPEG/PNG/GIF（首帧）/WebP/BMP。
- **独立查看窗**（`internal/app` `Viewer` + `internal/ui`）：每个查看窗拥有独立的预览模型、取消函数与流 token；关闭语义按路径去重（已打开则聚焦），可同时打开多个文件/多个视频；断线、重连、退出或关闭主窗口时全部取消并释放；`PlaybackFailed` 只接受当前查看窗当前 token。
- **视频流代理**（`internal/stream`）：仅监听 `127.0.0.1` 随机端口；随机 URL-safe token、无远程路径泄露；支持**多个并发有效 token**（每个查看窗各自持有、互不撤销），`Revoke(token)` 只撤销匹配项、`RevokeAll`/`Close` 撤销全部；GET/HEAD 与标准 HTTP `Range`（200/206/416，多段返回 `multipart/byteranges`）、每个请求独立只读句柄、撤销 token 立即取消并关闭句柄；不落盘、不整片读入内存。
- **错误分类**（`internal/remote`）：认证失败、私钥或口令错误、主机密钥不一致、未信任主机、连接超时、拒绝连接、路径不存在、权限不足、连接断开、操作取消及其它错误都有稳定类别。界面先显示中文短句；错误文本不包含密码或口令。
- **状态一致性**：每个标签的目录加载、每个查看窗的预览、符号链接解析与下载都绑定连接代次/请求序号；旧任务取消或结果被丢弃。标签页/窗口切换不共享目录状态，断线清空所有标签并关闭所有查看窗。未配置连接、配置损坏、目录不存在、断链或权限错误均不会导致崩溃。

## 数据位置

路径由 MyGo 的 `App.Path` 决定。打包版用户数据目录为 `%AppData%\Linux File Look`，开发版为 `%AppData%\Linux File Look Dev`；直接用 `go build` 生成的程序使用可执行文件名。目录内包含：

- `config.json`：主机的非敏感资料（`schema_version / last_connection_id / show_hidden / preview_visible（v0.1 遗留字段，现不再使用） / table_columns / connections`）。**不包含密码、口令或私钥内容。** 采用同目录临时文件 + 同步 + 原子重命名保存；损坏时备份为 `config.json.corrupt-*` 并以默认配置启动，界面提示“配置无法读取，已使用默认配置”。
- `known_hosts`：OpenSSH `known_hosts` 格式；首次信任时追加，严格匹配；写入失败仍允许本次连接并提示“主机指纹未能保存，下次会再次询问”。
- `logs/app.log`：运行日志（主机、用户名、标签/查看器标识、远程路径、操作结果与错误分类；不记录密码、口令、私钥内容或流 token URL）。
- Windows 凭据管理器：以应用标识为 service，键为 `conn/<连接ID>/password` 与 `conn/<连接ID>/key_passphrase`。私钥口令只在同一连接仍使用同一私钥路径时复用；更换私钥后旧口令不会被套用到新私钥。

## 工程结构

```text
main.go                     应用入口、MyGo 窗口与生产适配器（Secrets / sftpfs）
automation_e2e.go           仅 -tags e2e 时启用 MyGo 自动化插件（不进入产品构建）
internal/config/            配置模型、校验、原子读写、损坏降级
internal/remote/            Entry/FS/Reader 只读边界、错误分类与中文映射
internal/remote/sftpfs/     严格 known_hosts、密码/私钥认证、取消安全的只读 SFTP 客户端
internal/preview/           扩展名分类、二进制嗅探、文本截断、受限图片解码
internal/stream/            127.0.0.1 回环 HTTP Range 流代理与多 token 生命周期（按 token 独立撤销）
internal/app/               应用状态机：连接、凭据、BrowserWindow/BrowserTab（多标签、拖出窗口的模型与生命周期）、
                            Viewer（独立预览查看器、按路径去重、重试/关闭/多 token）、下载、断线重连
internal/ui/                原生 MyGo UI：浏览窗口根（browserRoot）、标签条（TabsBase + 新建/关闭/重排/拖出）、
                            窗口管理器（新建/聚焦/关闭原生窗口）、工具栏/侧栏/表格/状态栏/右键菜单、
                            独立查看窗（viewerRootFor + 视频控制）、连接与指纹弹窗
tools/testsftp/             仅用于本地手动验收的 OS-backed 只读 SFTP 夹具（不参与主程序）
```

三个真实边界保持独立：`remote`（数据源）、`preview`（分类/处理）、`stream`（流代理）。`remote`、`preview`、`stream`、`config` 均不导入 MyGo UI；`internal/ui` 不直接调用 SFTP。

## 测试与验证

### 自动化检查

以下检查均已实际执行并通过：

```powershell
$env:GOTOOLCHAIN='go1.27.3'; $env:GOPROXY='https://goproxy.cn,direct'; $env:GOSUMDB='sum.golang.google.cn'
go test -count=1 ./... -timeout 240s
go vet ./...
go tool mygo vet ./...
go build ./...
go tool mygo build .
```

覆盖概要：

- `internal/app`：连接/凭据（含 Windows 凭据接口抽象、口令失效、主机密钥确认、断线/重连）、导航/历史、隐藏文件、多标签模型（AddTab/CloseTab/MoveTab/DetachTab/RemoveBrowserWindow、主窗末标签替换、标签独立导航/选择/排序/历史、断线清理与重连恢复、旧代次丢弃）、独立查看器（打开/同路径去重/重试/播放失败/关闭 hook、选择不触发读取、多选批量预览过滤、多查看器与多视频 token 隔离）、下载成功/取消/大小不符/延迟闭包隔离等；使用可控调度器和 fake FS，不依赖真实网络。
- `internal/ui`：用 `ui.NewTester` 驱动真实 Root 与独立查看窗 Root、连接管理/删除确认/主机密钥 Esc 取消、地址编辑与错误、排序/隐藏、标签条（`+`/Ctrl+T/Ctrl+W/关闭/重排/拖出成新窗口的模型与界面状态）、右键菜单项、状态栏下载进度、查看窗内全屏往返、900×560 布局、真实 `ui.VideoPlayer` 控件、进度拖动/键盘 seek 保护、剪贴板选择复制等；断言无未追踪信号读取、无所有权误写、无静态 Effect。
- `internal/remote/...`：真实 `x/crypto/ssh` + `pkg/sftp` 回环协议测试服务器覆盖密码/私钥（含口令）、首次指纹信任/拒绝/保存失败警告、mismatch/revoked 拒绝、只读 API 无写请求、取消/关闭、断线分类。
- `internal/stream`：`httptest` + fake `ReaderAt` 覆盖全部 Range、HEAD、405/404、多 token 并存与独立撤销、`RevokeAll`/`Close`、并发 `Activate`、阻塞 Open/ReadAt/响应写的取消与句柄关闭。
- `internal/preview` / `internal/config`：分类/嗅探/截断/图片限制与全部图片格式、解码防护；配置默认值、损坏备份、原子保存、凭据不落盘等。

当前环境没有可用的 C 编译器，`-race` 无法启用；未进行竞态检测器验证。

### 真实桌面端到端验收（回环 SFTP 夹具）

本机没有真实 Linux 主机，但使用 `tools/testsftp` 启动了真实的 SSH/SFTP 协议服务（OS 文件系统映射到虚拟 POSIX 根），并通过 MyGo automation 驱动实际运行的 Windows 原生应用。v0.2 改动使用隔离的临时 `APPDATA` 与 `-tags e2e` 构建重新走查：

- 无配置启动：主窗口顶部出现标签条（初始「新标签页」+ 右侧 `+`）、工具栏、侧栏、空状态；从「连接」打开连接管理，填 `127.0.0.1:18022 / viewer / viewer-pass`（不保存凭据），首次出现 `SHA256:` 指纹确认，信任后面板标题更新为 `viewer`，家目录加载 13 项原始/11 项可见。
- 标签页：点击 `+`（无障碍名「新建标签页」）新增标签并切换，新标签加载家目录；在第二标签双击进入 `media` 后，标签标题与窗口标题更新为 `media`；切回第一标签恢复 `/home/viewer` 与文件列表；`Ctrl+T` 新建第三个标签并选中；`Ctrl+W` 关闭活动标签后前一标签选中；主窗口最后一个标签被 `Ctrl+W` 关闭时自动替换为新标签并重新加载家目录。
- 拖出独立浏览窗口：在真实原生窗口内按住 `media` 标签拖到内容区松手，生成新窗口 `media — Linux File Look`（同样带完整标签条/工具栏/侧栏/文件列表/状态栏，活动标签保留 `/home/viewer/media`），原主窗只保留 `viewer` 标签；再把主窗唯一标签拖出，新窗口得到该标签，主窗自动补一个从家目录加载的新标签；独立窗口内聚焦其唯一标签按 `Delete` 关闭后，该独立窗口自动关闭，主窗、查看窗不受影响。
- 独立查看窗：双击 `notes.txt` 打开 `notes.txt — Linux File Look`：头部显示 `notes.txt`、`TXT · 1.11 KB`、可访问的「下载此文件」图标按钮与「只读」徽章，正文只读文本（含长行，可滚动/选中）；再次在主窗双击 `notes.txt` 不新增窗口，仍只有原查看窗并被聚焦。双击 `photo.png` 打开第二个独立窗口，头部显示 `photo.png`、`PNG · 238 B · 64 × 48`、只读徽章，图片等比适应窗口。窗口列表确认主窗口 + 两个查看窗同时存在，标题动态正确；日志中可见 `viewer start/ready`、`viewer focus existing`、`tab detached` 等记录，无错误横幅或崩溃日志。
- 独立窗口关闭与清理：独立浏览窗最后一个标签关闭后从窗口列表消失；查看窗重开去重。
- 历史 v0.1 已实测项（连接失败/私钥认证、损坏配置、隐藏文件/排序、视频播放/拖动/全屏、下载 `.part`、真实 server 断线重连等）的协议、状态机与视图逻辑由当前 `go test ./...` 重新覆盖；其中 v0.2 新布局下的真实视频窗口播放与下载对话框未在本次回环自动化中逐项重跑。

本次 v0.2 走查截图保存在本次验收的临时目录（未写入仓库）；产品构建产物位于 `build/windows-amd64/`。

### 未在真实环境实测的项目

- **真实远程 Linux 主机**：所有真实协议验证均为本机回环 SSH/SFTP 夹具；未连接外部服务器或公网。
- **v0.2 真实视频多窗口播放**：本次回环夹具缺少 `media/flower.mp4` 源文件（`media` 目录为空），真实窗口只走查了文本/图片查看窗与标签/窗口生命周期；多查看窗、多视频独立 token、播放失败/重试由 `internal/app`、`internal/stream` 与 `internal/ui` 自动化测试覆盖，未在本次真实桌面会话播放 MP4。
- **v0.2 下载对话框与真实 e2e 退出路径**：下载逻辑由测试覆盖；查看窗头部「下载此文件」与独立窗口关闭全部后退出未在本次自动化会话逐一点击（关闭主窗口的清理由 `windowManager` 单测与 `TestShellCleanupShutsDownApp` 覆盖）。
- **真实 OS 符号链接**：本机账户缺少创建符号链接的权限，夹具未生成真实符号链接；符号链接的协议解析、跟随、断链/权限错误由内存 VFS 协议测试与控制器/界面测试覆盖，未做真实 Windows 文件系统链接的手动验收。
- **音频听感**：视频画面、播放状态、进度、静音/音量状态已实测，但未进行人工听觉确认。
- **其它视频容器/编码**：官方保证的 MP4（H.264 + AAC）已实测；MKV/WebM/AVI/MOV 等仅按规格“尽力尝试”，未逐个验证。
- **真实 125%/150% Windows 显示缩放与多显示器**：布局在 DIP 坐标下按 900×560 / 1280×800 测试和实际运行验证；未逐一在物理缩放/多屏环境走查。
- **`-race`**：环境无 gcc/cgo，未运行。
- **取消下载的交互式手动卡点**：由 `internal/app` 的阻塞 fake 测试确定性覆盖；真实回环下载速度很快，未用超大文件手动演练取消按钮。
- 真实 Linux 凭证管理器回退、代理/跳板机/SSH config/agent/多因素等按规格不在 v0.1 范围内。

## 可复现的手动验收夹具（可选）

`tools/testsftp` 是仅供测试的本地回环只读 SFTP 服务，不参与主程序编译逻辑（使用现有依赖）。

```powershell
# 1. 构建并初始化测试夹具（$env:TEMP\lfl-e2e\root）
go build -o .mygo\testsftp\testsftp.exe .\tools\testsftp
.\.mygo\testsftp\testsftp.exe -init-fixtures

# 2. 启动只读 SFTP 服务（仅 127.0.0.1:18022，账号 viewer / viewer-pass）
.\.mygo\testsftp\testsftp.exe -addr 127.0.0.1:18022 -root "$env:TEMP\lfl-e2e\root" `
  -host-key-file "$env:TEMP\lfl-e2e\host_key"

# 3. 另开终端运行开发版应用连接 127.0.0.1:18022，首次信任界面显示的 SSH-ED25519 指纹
go tool mygo dev
```

- 夹具生成脚本会创建中文文件名、隐藏文件、大文本、二进制、PNG、损坏 JPEG 及 `media/flower.mp4`（若 `$env:TEMP\lfl-e2e\media\flower.mp4` 存在则复制）。还可通过 `-authorized-key` 启用公钥认证。
- 如需自动驱动，使用 `go build -tags e2e` 编译（启用 `automation_e2e.go` 中的插件），设置 `MYGO_AUTOMATION` 后配合与项目同版本的 `mygo-automation` CLI；产品构建不包含该插件。
- `tools/testsftp` 仅绑定回环地址并拒绝写入；请勿将其作为真实 SSH 服务部署。

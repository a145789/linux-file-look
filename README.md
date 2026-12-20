# Linux File Look v0.1

一个只读的 Windows 桌面小工具：通过 SSH/SFTP 浏览 Linux 主机上的文件，并在右侧直接预览文本、图片和视频。**全程不修改远程文件。**

- 应用名：Linux File Look
- 应用标识：`dev.linuxfilelook.app`
- 版本：`0.1.0`
- 平台：Windows x64
- Go module：`linux-file-look`
- UI 框架：MyGo `v1.0.0-beta.14`（原生 UI，Go 描述）

实现范围严格按 [BUILD_SPEC.md](BUILD_SPEC.md)：单窗口、单活动连接、只读浏览、文本/图片/视频预览、单个文件下载、复制远程路径；不包含上传、删除、重命名、编辑保存、终端、搜索、多标签、插件、缓存或自动更新。

## 界面

界面参考 Windows 11 文件资源管理器，同时保留全部只读边界与交互语义：

- 顶部命令栏使用图标导航、圆角面包屑地址栏与轻量操作按钮；左侧为「位置 / 已保存的连接」导航窗格，中间是详细信息列表，右侧是可折叠的只读预览窗格。
- 自动跟随系统浅色 / 深色外观，使用 Fluent 风格的表面层级、细分隔线、柔和选中态与清晰焦点环。
- 文件列表使用按类型着色的内嵌矢量图标（文件夹、文本、日志、代码、图片、视频、压缩包、二进制等），保留排序、列宽拖动、多选、隐藏文件与右键菜单。
- 连接管理、首次主机指纹确认、通知条、空 / 加载 / 错误状态及视频播控均采用同一套视觉语言；文本、图片与视频预览只在右侧只读呈现，不改变远程文件。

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
5. 连接后默认进入远程家目录（已通过远端 `RealPath` 规范化）。工具栏提供后退、前进、上一级、刷新、面包屑/可编辑地址栏、隐藏文件开关、预览开关、下载、连接/断开。
6. 单击文件即自动预览；双击或 Enter 打开文件夹/预览文件；符号链接通过 `Stat` 跟随后再决定进入目录或预览文件。
7. 下载只作用于单个普通文件：先写 `<目标>.part`，校验字节数后再原子重命名，不覆盖/截断原目标直到成功。下载完成后显示保存路径；取消或失败会清理 `.part`。

常用快捷键：

| 快捷键 | 操作 |
|---|---|
| `Ctrl+L` | 编辑并全选当前远程路径（仅接受 `/` 开头的绝对路径） |
| `Alt+←` / `Alt+→` / `Alt+↑` | 后退 / 前进 / 上一级 |
| `F5` | 刷新当前目录 |
| `Esc` | 取消地址编辑、关闭弹窗，或退出视频全屏 |

## 只读与错误边界

- **远程数据源**（`internal/remote`、`internal/remote/sftpfs`）：仅使用 SFTP 的 RealPath / ReadDir / Stat / Open(只读) / Close；不执行远端命令，不调用任何写文件、改名、删除、上传 API。主机密钥严格通过 `known_hosts` 校验，绝不使用 `InsecureIgnoreHostKey`。
- **预览处理**（`internal/preview`）：文本只读前 256 KiB（先取前 8 KiB 做 NUL/UTF-8 二进制嗅探），非法 UTF-8 字节替换为 `�`，超出明确提示截断；图片限制 64 MiB、单边 16384 像素、总像素 1 亿，并在完整解码前先用 `DecodeConfig` 拒绝超限声明；支持 JPEG/PNG/GIF（首帧）/WebP/BMP。
- **视频流代理**（`internal/stream`）：仅监听 `127.0.0.1` 随机端口；随机 URL-safe token、无远程路径泄露；GET/HEAD 与标准 HTTP `Range`（200/206/416，多段返回 `multipart/byteranges`）、每个请求独立只读句柄、撤销 token 立即取消并关闭句柄；不落盘、不整片读入内存。切换/隐藏预览、断线、关闭窗口或应用退出时都会撤销 token 并关闭播放器。
- **错误分类**（`internal/remote`）：认证失败、私钥或口令错误、主机密钥不一致、未信任主机、连接超时、拒绝连接、路径不存在、权限不足、连接断开、操作取消及其它错误都有稳定类别。界面先显示中文短句；错误文本不包含密码或口令。
- **状态一致性**：目录加载、文件预览、符号链接解析、下载都绑定连接代次/请求序号；旧任务取消或结果被丢弃。未配置连接、配置损坏、目录不存在、断链或权限错误均不会导致崩溃。

## 数据位置

路径由 MyGo 的 `App.Path` 决定。打包版用户数据目录为 `%AppData%\Linux File Look`，开发版为 `%AppData%\Linux File Look Dev`；直接用 `go build` 生成的程序使用可执行文件名。目录内包含：

- `config.json`：主机的非敏感资料（`schema_version / last_connection_id / show_hidden / preview_visible / table_columns / connections`）。**不包含密码、口令或私钥内容。** 采用同目录临时文件 + 同步 + 原子重命名保存；损坏时备份为 `config.json.corrupt-*` 并以默认配置启动，界面提示“配置无法读取，已使用默认配置”。
- `known_hosts`：OpenSSH `known_hosts` 格式；首次信任时追加，严格匹配；写入失败仍允许本次连接并提示“主机指纹未能保存，下次会再次询问”。
- `logs/app.log`：运行日志（主机、用户名、远程路径、操作结果与错误分类；不记录密码、口令、私钥内容或流 token URL）。
- Windows 凭据管理器：以应用标识为 service，键为 `conn/<连接ID>/password` 与 `conn/<连接ID>/key_passphrase`。私钥口令只在同一连接仍使用同一私钥路径时复用；更换私钥后旧口令不会被套用到新私钥。

## 工程结构

```text
main.go                     应用入口、MyGo 窗口与生产适配器（Secrets / sftpfs）
automation_e2e.go           仅 -tags e2e 时启用 MyGo 自动化插件（不进入产品构建）
internal/config/            配置模型、校验、原子读写、损坏降级
internal/remote/            Entry/FS/Reader 只读边界、错误分类与中文映射
internal/remote/sftpfs/     严格 known_hosts、密码/私钥认证、取消安全的只读 SFTP 客户端
internal/preview/           扩展名分类、二进制嗅探、文本截断、受限图片解码
internal/stream/            127.0.0.1 回环 HTTP Range 流代理与 token 生命周期
internal/app/               应用状态机：连接、凭据、导航/历史、预览编排、下载、断线重连
internal/ui/                原生 MyGo UI：主壳/工具栏/侧栏/表格/状态栏/右键菜单、连接与指纹弹窗、预览与视频控制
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

- `internal/app`：连接/凭据（含 Windows 凭据接口抽象、口令失效、主机密钥确认、断线/重连）、导航/历史、隐藏文件、预览防抖与代次隔离、图片/文本/二进制/视频状态、下载成功/取消/大小不符/延迟闭包隔离等；使用可控调度器和 fake FS，不依赖真实网络。
- `internal/ui`：用 `ui.NewTester` 驱动真实 Root、连接管理/删除确认/主机密钥 Esc 取消、地址编辑与错误、排序/隐藏/预览折叠、右键菜单项、状态栏下载进度、全屏往返、900×560 布局、真实 `ui.VideoPlayer` 控件、进度拖动/键盘 seek 保护、剪贴板选择复制等；断言无未追踪信号读取、无所有权误写、无静态 Effect。
- `internal/remote/...`：真实 `x/crypto/ssh` + `pkg/sftp` 回环协议测试服务器覆盖密码/私钥（含口令）、首次指纹信任/拒绝/保存失败警告、mismatch/revoked 拒绝、只读 API 无写请求、取消/关闭、断线分类。
- `internal/stream`：`httptest` + fake `ReaderAt` 覆盖全部 Range、HEAD、405/404、token 撤销/轮换、并发、阻塞取消与句柄关闭。
- `internal/preview` / `internal/config`：分类/嗅探/截断/图片限制与全部图片格式、解码防护；配置默认值、损坏备份、原子保存、凭据不落盘等。

当前环境没有可用的 C 编译器，`-race` 无法启用；未进行竞态检测器验证。

### 真实桌面端到端验收（回环 SFTP 夹具）

本机没有真实 Linux 主机，但使用 `tools/testsftp` 启动了真实的 SSH/SFTP 协议服务（OS 文件系统映射到虚拟 POSIX 根），并通过 MyGo automation 驱动实际运行的 Windows 原生应用；另用已下载的 1.1 MB CC0 H.264/AAC `flower.mp4` 验证系统 Media Foundation 解码。已实际走查：

- 首次启动无配置的空状态；打开“连接管理”新建密码连接；输入错误密码显示“认证失败”并保留资料；改正密码后成功连接。
- 首次主机指纹弹窗显示 `127.0.0.1:18022` / `ssh-ed25519` / 完整 `SHA256:`，信任后写入 `known_hosts`；再次连接不重复询问；停止服务并换用不同主机密钥后，重连被拒绝并显示“主机密钥不一致，已拒绝”，`known_hosts` 未被改写。
- 密码与私钥认证；带口令 OpenSSH 私钥、无口令私钥；Windows 凭据管理器保存与重启后复用（密码/口令留空沿用占位符）；更换私钥路径后旧口令不再复用；原生“浏览…”选择私钥与原生“保存”对话框均实际走通。
- 家目录加载（13 项原始/11 项可见）、面包屑、后退/前进/上一级/刷新、`Ctrl+L` 输入绝对路径、非法相对路径保留输入并显示错误、不存在绝对路径进入目录错误态且计入后退/前进历史、`/var/log` 与中文含空格文件名/目录。
- 隐藏文件显示/隐藏与偏好保存；隐藏已选 dotfile 时选择与预览同时清除；按名称/大小升降序排序且文件夹恒在前。
- 文本预览（中文、Tab、长行水平滚动、空文件、>300 KiB 截断提示）；图片预览（PNG 等比适应、损坏 JPEG 提示与下载按钮）；二进制文件显示“不支持预览此类型”并可下载；切换/隐藏预览会停止旧预览。
- MP4 在应用内播放：画面经回环 HTTP 流到达 Media Foundation；进度推进、暂停停住、播放恢复、点击进度条 seek 到目标位置、音量滑块、静音切换、全屏进入/`Esc` 退出；隐藏预览再显示会重新打开播放器并从起点开始；切换/关闭时旧播放器被关闭。
- 下载 `notes.txt` 到指定路径：成功后字节数与 SHA-256 与远端一致、无 `.part` 残留、成功 Banner 显示保存路径。
- 应用退出（包括播放中关闭）日志出现 `shutdown complete` 且进程正常退出；远端文件全程未被修改。
- 拖动列宽改变“类型”列宽度后，`config.json` 的 `table_columns` 持久化且重新挂载后生效；配置中未出现密码、口令或私钥标记。

验收画面保存在被忽略的 `.mygo/e2e/screenshots/`（连接管理、指纹确认、已连接文件列表、文本/图片/视频预览、视频全屏）。

### 未在真实环境实测的项目

- **真实远程 Linux 主机**：所有真实协议验证均为本机回环 SSH/SFTP 夹具；未连接外部服务器或公网。
- **真实 OS 符号链接**：本机账户缺少创建符号链接的权限，夹具未生成真实符号链接；符号链接的协议解析、跟随、断链/权限错误由内存 VFS 协议测试与控制器/界面测试覆盖，未做真实 Windows 文件系统链接的手动验收。
- **音频听感**：视频画面、播放状态、进度、静音/音量状态已实测，但未进行人工听觉确认。
- **其它视频容器/编码**：官方保证的 MP4（H.264 + AAC）已实测；MKV/WebM/AVI/MOV 等仅按规格“尽力尝试”，未逐个验证。
- **真实 125%/150% Windows 显示缩放与多显示器**：布局在 DIP 坐标下按 900×560 / 1280×800 测试和实际运行验证；未逐一在物理缩放/多屏环境走查。
- **`-race`**：环境无 gcc/cgo，未运行。
- **取消下载的交互式手动卡点**：由 `internal/app` 的阻塞 fake 测试确定性覆盖；真实回环下载速度很快，未用超大文件手动演练取消按钮。下载成功与原生保存对话框已实测。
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

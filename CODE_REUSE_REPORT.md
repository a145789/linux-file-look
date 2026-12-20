# 自写代码替换为成熟库评估报告

日期：2026-12-20  
范围：当前工作区全部 Go 源码（产品代码、`tools/`、测试）。本报告最初为静态评估；P1 已按评估落地，实际结果见第 9 节，P2/P3 未改。

## 1. 结论

这个项目整体上**不是“重复造轮子严重”**。SSH/SFTP、图片解码、系统凭据、原生 UI、视频播放器已经分别交给 `x/crypto/ssh`、`pkg/sftp`、标准库 `image`、`x/image`、MyGo 等成熟实现。真正值得替换的自写代码主要只有一处：

1. **优先做：**`internal/stream` 自己实现的 HTTP Range 解析、响应头拼装和流式复制，换成标准库 `net/http.ServeContent`。预计产品代码净减少约 **140–160 行**，相关 Range 单测最多可再减少约 **170 行**。
2. **可选，仅影响开发夹具：**`tools/testsftp` 自写的 SSH/SFTP 测试服务器及虚拟 POSIX 文件系统，可换成 `rclone serve sftp --read-only`。服务端主体约 796 行，补回小型夹具初始化入口后净减少约 **760–780 行非产品代码**，但会失去虚拟 POSIX 根目录、符号链接语义、故障注入等测试能力，因此只适合作为手工验收夹具，不建议为“减行数”贸然替换。
3. **收益太小，不建议：**原子写配置、known_hosts 追加、文本嗅探、下载复制循环等。把几十行换成第三方依赖，省下的代码有限，还会牺牲故障注入或引入平台兼容风险。

代码基线（Go 文件物理行数，含空行与注释）：

| 类别 | 文件数 | 行数 |
|---|---:|---:|
| 产品运行时代码（`main.go` + `internal/` 非测试） | 20 | 7,798 |
| `tools/` 开发与验收工具 | 4 | 1,937 |
| `automation_e2e.go`（仅 `e2e` 构建标签） | 1 | 7 |
| `_test.go` 测试 | 24 | 19,469 |

因此，即使完成最值得做的第 1 项，产品代码也只减少约 **2%**。这是正常现象：剩余大部分自写代码表达的是产品策略和生命周期约束，不是通用算法。

## 2. 优先级总表

| 优先级 | 位置 | 自写内容 | 可用的成熟实现 | 预计净减少 | 建议 |
|---|---|---|---|---:|---|
| P1 | `internal/stream/stream.go` | Range 解析、206/416、响应头、复制循环 | 标准库 `net/http.ServeContent` | 产品 140–160 行；测试最多 170 行 | **推荐替换**，保留现有 token/取消/句柄关闭与短读中止逻辑 |
| P2 | `tools/testsftp/main.go`、`fs.go` | SSH/SFTP 测试服务器、虚拟 POSIX 根目录与只读文件系统 | `rclone serve sftp --read-only`（外部开发工具） | 非产品约 760–780 行 | **仅手工验收场景可选**；精确协议/符号链接语义会丢失 |
| P3 | `internal/config/store.go` | `writeFileAtomic` | `github.com/natefinch/atomic` | 约 30 行 | 不建议，依赖换来的收益太小，并削弱故障注入测试 |
| P3 | `internal/preview/text.go` | `readAtPrefix` 与分段读取 | 标准库 `io.ReadAll` + `io.NewSectionReader` | 约 20–30 行 | 可选小整理，不是关键项 |
| P3 | `internal/app/download.go` | 手动 `ReadAt`/`Write` 循环 | 标准库 `io.CopyBuffer` + 自定义进度 Writer | 约 15–25 行 | 不建议为省行数改，取消、短读、进度语义都需重新验证 |
| — | `internal/remote/sftpfs/knownhosts.go` | known_hosts 写入与错误归类 | `github.com/skeema/knownhosts` | 约 20–40 行 | 不建议；核心解析/校验已经在用 `x/crypto/ssh/knownhosts`，剩余是首次信任交互，不是通用库能替代的 |

## 3. P1：视频流代理改用 `http.ServeContent`

### 3.1 现状与证据

[internal/stream/stream.go](internal/stream/stream.go) 共 629 行，其中：

- `serveHTTP`（311–414 行）手工判断 Range、设置 `Content-Type` / `Accept-Ranges` / `Content-Length` / `Content-Range`、区分 200/206、用 `io.CopyBuffer` 复制；
- `parseRangeHeader`、`parseSingleRange`、`parseDigits`（493–629 行，137 行）自行解析字节范围、处理溢出、后缀范围、多段范围和 416；
- [internal/stream/range_test.go](internal/stream/range_test.go) 169 行几乎全部在测这个手写解析器。

`serveHTTP` 加解析器一共 319 行，是本项目里最大的一块“标准协议处理自己写”。

### 3.2 替换方式

Go 1.27.3 标准库的 `http.ServeContent(w, r, name, modtime, content io.ReadSeeker)` 已经负责：

- 单段/多段 `Range`、`If-Range` 等条件请求；
- `200` / `206` / `416`、`Content-Range`、`Content-Length`、`Accept-Ranges`；
- `HEAD` 与 `Content-Type` 推断（本项目仍应显式设置 `Content-Type`，避免它为了嗅探而额外读取远端文件）；
- 按 Seek 定位分段，再复制响应体。

适配点很小：

1. `remote.Reader` 只实现 `io.ReaderAt`，用 `io.NewSectionReader(reader, 0, tok.size)` 包装后即得到带独立偏移的 `io.ReadSeeker`。
2. 保留现有 `GET`/`HEAD` 限制、token 查找、独立 `Open`、`context.AfterFunc` 关闭句柄、撤销返回 404、打开失败返回 502/触发回调。
3. 保留 `Cache-Control: no-store` 和 `ContentTypeFor`。注意 `ServeContent` 不允许调用方指定复制缓冲大小，当前自写的 64 KiB `sync.Pool` 会被标准库内部缓冲策略取代；`TestStreamingBoundedBuffer` 应改为验证“读请求/内存仍有明确上限”，而不是继续断言固定的 64 KiB 分块。

替换后可以删除 `parseRangeHeader` / `parseSingleRange` / `parseDigits` 及对应 `rangeOutcome`，`serveHTTP` 中设置范围响应头和手工复制的主体也可交给标准库。扣掉包装代码后，预计产品净减少 **140–160 行**；`range_test.go` 不再需要存在，测试侧最多再少 **约 170 行**（实际仍应保留流服务的边界集成测试）。

### 3.3 必须注意的行为差异

这不是一行替换，以下差异必须在改前明确接受或补适配：

1. **远端读失败/提前 EOF 的检测不能丢。** 标准库 `ServeContent` 内部对 `io.CopyN` 的错误不返回给调用方，直接换会失去当前“远端短读时 `panic(http.ErrAbortHandler)`、通知错误回调、避免客户端把截断响应当完整”的保证。需要包一层带计数的 `ResponseWriter` 或可记录错误的读取器，在 `ServeContent` 返回后核对实际写入字节数；不足则触发中止并走现有 `notifyError` / 句柄关闭逻辑。这是本次替换最关键的改造点。
2. **多段 Range 行为改变。** 当前合法多段请求被忽略并返回 `200` 整文件；`ServeContent` 会生成 `206 multipart/byteranges`。标准行为更完整，但 `TestMultiRangeIgnored` 等现有断言要调整。
3. **空文件带 Range 的状态码改变。** 当前实现对空文件任何 Range 返回 `416`；Go 1.27.3 的 `ServeContent` 对空文件忽略 Range 并返回 `200`。若产品契约必须坚持 416，应在调用前保留一个很小的空文件判断。
4. **错误响应细节可能改变。** 非法 Range 的正文、部分响应头（`Cache-Control` 可能被 `ServeContent` 在错误响应中清掉）以及条件请求行为会和当前手写响应不同；需要同步调整契约测试，而不是继续断言每个内部响应头字节一致。
5. **非 GET/HEAD 仍要自己拦截。** `ServeContent` 不负责 405；现有方法检查保留。token 校验、回环绑定、生命周期也继续由现有 `Service` 管理。

结论：这是收益最大、依赖成本为零（标准库）且最符合“用成熟实现替代自写协议处理”的一项，建议作为唯一确定的改造。

## 4. P2：验收用 SFTP 服务器可改用 `rclone`

### 4.1 现状

[tools/testsftp/main.go](tools/testsftp/main.go)（406 行）自行实现：

- SSH 服务配置、密码/公钥认证、连接与会话管理、优雅关闭；
- 只接受 `session` + `sftp` 子系统的请求路由；
- 监听地址限制、主机密钥生成/复用、`READY` 就绪标记。

[tools/testsftp/fs.go](tools/testsftp/fs.go)（390 行）自行实现：

- 本地 Windows 目录到虚拟 POSIX `/` 的路径映射；
- 越界、反斜杠、盘符、ADS、尾随点/空格的拒绝；
- 符号链接逐段求值（最多 40 次）、断链/权限错误映射；
- `pkg/sftp.RequestServer` 的 `Fileread` / `Filewrite` / `Filecmd` / `Filelist` / `Lstat` / `RealPath` / `Readlink` 处理器与只读约束。

这是工具代码里最大的自写块，且 `pkg/sftp.NewServer(ch, sftp.ReadOnly())` 虽已存在并用于一个测试，但**不能直接替代它**：v1.13.13 的 `WithServerWorkingDirectory` 只影响相对路径，Windows 上的绝对 SFTP 路径仍按本机路径解释，没有 chroot/虚拟 POSIX 根目录能力，不能保留现在的路径与符号链接契约。这是已核实过的 API 限制，不应把“改用 `pkg/sftp.NewServer`”当作零成本方案。

### 4.2 成熟替代品

`rclone serve sftp` 是成熟的 SFTP 服务实现，官方支持 `--read-only`、`--addr`、`--user`、`--pass`、`--key`、`--authorized-keys`。例如：

```powershell
rclone serve sftp "$env:TEMP\lfl-e2e\root" `
  --addr 127.0.0.1:18022 `
  --user viewer --pass viewer-pass `
  --key "$env:TEMP\lfl-e2e\host_key" `
  --read-only
```

这样 `tools/testsftp/main.go` 与 `fs.go` 合计 **796 行**中的服务端主体可删除，只保留 `fixtures.go`（358 行）作为夹具生成逻辑，再加一个很小的初始化入口，以及 `cmd/verify`（783 行）用产品客户端做验证。因为当前 `main.go` 还兼做 `-init-fixtures` 入口，替换后需要补一个约 20–40 行的初始化命令或脚本调用 `initFixtures`，所以净减少约为 **760–780 行**。`rclone` 是独立的开发工具，不会进入应用二进制，也不改变产品依赖。

### 4.3 代价与判断

- **不再保证虚拟 POSIX 法规语义。** rclone 通常把本地根映射为 SFTP 根，但 Windows 符号链接、断链、路径越界别名、盘符屏蔽是否与当前 `osFS` 完全一致，需要重新验收；不一致时不能用它验证这部分契约。
- **rclone 会响应少量 shell 命令**（官方文档列出的主要是 `md5sum`、`sha1sum`、`df`）。产品客户端不会调用，但夹具不再是“除 SFTP 子系统外全部拒绝”的严格探针。
- **失去可编程故障注入和请求记录。** 当前 `verify`/GUI 能依赖的确定性行为、自定义主机密钥输出、`READY` 标记，需要脚本或额外包装层补足。
- 它只是开发/手工验收工具。产品代码减少 **0 行**；如果目标是让仓库更小、维护更省心，才值得做，而且建议先并行跑一轮 rclone 与现有夹具的验收对比。

结论：**条件性可选，不是产品重构优先级**。只有“真实协议手工验收”是目标、且确认不需要保留虚拟 POSIX/符号链接探针时才换。

## 5. P3：收益有限的小项

### 5.1 原子写配置

[internal/config/store.go](internal/config/store.go) 的 `writeFileAtomic` 约 44 行，做同目录临时文件、`Chmod(0600)`、`Write`、`Sync`、`Close`、`Rename` 及失败清理。

- `github.com/google/renameio/v2` 是常见候选，但官方 README 明确说明：**Windows 上不导出任何函数**，不适用于本项目，不能推荐。
- `github.com/natefinch/atomic` v1.0.1 在 Windows 使用 `MoveFileExW(REPLACE_EXISTING|WRITE_THROUGH)`，API 上可用 `atomic.WriteFile(path, bytes.NewReader(encoded))` 替代主体，加上空路径检查、父目录创建和错误包装后，净节省约 **30 行**。
- 代价是引入一个维护活跃度低的小依赖，并遮蔽当前 `renameFile` 故障注入与逐阶段错误测试。为了 30 行不值得；它也没有减少损坏文件备份和恢复逻辑。

结论：保持自写，不建议仅为了行数替换。

### 5.2 文本前缀读取与下载循环

- [internal/preview/text.go](internal/preview/text.go) 的 `readAtPrefix` 及分段读取，可用 `io.NewSectionReader` + `io.ReadAll` 替代一部分，预计省 20–30 行；但必须保留“先只读 8 KiB 做二进制嗅探，确认是文本才继续读”“未知大小额外探测第 `TextLimit+1` 字节”这两个远程 I/O 约束，收益有限。
- [internal/app/download.go](internal/app/download.go) 的读循环可以改写成 `io.CopyBuffer` + 进度 `io.Writer` 包装，省 15–25 行；但远端短读、取消、0 字节无进展、未知总大小、每 100 ms/1 MiB 的进度节流、出错后的 `.part` 清理都要重新验证，属于容易“省行数但引入回归”的改动。

这两项可当顺手整理，不建议单独立项。

## 6. 明确不建议替换的部分

| 模块 | 为什么看起来能换 | 为什么保留 |
|---|---|---|
| `internal/preview/classify.go`、`text.go`、`image.go` | 可找 MIME 识别/图像处理库 | 这里是产品策略：先按扩展名决定是否读取远端、只对未知扩展名嗅探、非法 UTF-8 超过 10% 才判二进制、解码前用 `DecodeConfig` 限制 64 MiB/16384 边/1 亿像素。`mimetype`、文件魔数库或 `imaging` 都不是等价实现；图片解码已经复用标准库和 `x/image`。 |
| `internal/remote/sftpfs/*`（约 1,210 行） | 是否可换一个带 context 的 SFTP 客户端 | 核心协议已经在用 `x/crypto/ssh` + `pkg/sftp`。自写部分主要补 `pkg/sftp` 无 context 的 `Stat/Open/RealPath/ReadAt` 取消问题、读取句柄关闭宽限、认证/主机密钥/传输错误分类和敏感字段脱敏。没有主流成熟 Go 库能以更少代码等价提供这些语义；`skeema/knownhosts` 只能替代 known_hosts 写入的很小一段。 |
| `internal/app/*`（约 2,500 行） | 状态机/任务调度库 | `gen`、`navReq`、`previewReq`、`downloadID` 与 MyGo 信号、协程投递、取消和“只接受最后一次结果”绑定，是界面一致性约束。通用状态机或 worker 库不会消掉这些校验，反而增加桥接层。 |
| `internal/ui/preview.go` 的 `seekGuard`、播放控制 | 通用播放器控件 | MyGo 的 `VideoPlayer` 只提供播放能力；`seekGuard` 防止播放器旧进度把用户刚拖动的滑块拉回，属于与当前播放器信号模型绑定的必要逻辑。没有可插入的成熟控件能替代。 |
| `tools/testsftp/cmd/verify`、`internal/remote/sftpfs/testvfs_test.go` | 测试代码很长 | 这些是带故障注入、阻塞钩子、只读请求断言的真实协议测试探针，本身就是在复用 `x/crypto/ssh`/`pkg/sftp` 协议实现；换成普通测试库只会降低覆盖。 |
| `internal/ui/*` 表单、布局、列表 | 找 UI 组件库 | 已按要求使用 MyGo 原生控件；再引入其他 UI 库与固定框架版本冲突。 |

## 7. 建议的落地顺序

1. **只做 P1**：将 `stream.go` 的 Range/响应生成切到 `http.ServeContent`；补“客户端计数 + 远端短读中止”包装；更新 Range 单测为少量边界集成测试。完成后跑 `go test ./internal/stream ./internal/app ./internal/ui`、`go vet ./...` 和 `go tool mygo vet ./...`。
2. **观察是否需要 P2**：如果以后还需要在无 Linux 主机的 Windows 上做手工 GUI 验收，可新增一份 rclone 启动说明做对照，不必立刻删除 `testsftp`。待确认符号链接/虚拟路径不再作为验收依赖后，再删除 `main.go`/`fs.go`。
3. **不做 P3**：除非未来出现第二处原子写或第二处 known_hosts 写入，否则不要为几十行增加新依赖。

## 8. 实施结果（P1 已完成）

- `internal/stream/stream.go`：629 → 536 行，**净减少 93 行**。比原先估计的 140–160 行少，是因为实际加入了必要的安全包装：标准库不返回响应体复制错误，所以保留了远端错误记录、提前 EOF 检测、无进展保护、HEAD 响应体抑制和写入错误识别。
- 删除 `internal/stream/range_test.go`（169 行）；`internal/stream/stream_test.go` 2400 → 2458 行（多段响应改为按标准 `multipart/byteranges` 断言，并补充了无效 Range 的打开/关闭/零读取生命周期断言）。流服务测试净减少 **111 行**。
- 产品运行时代码合计 7,798 → 7,705 行（**−93 行，约 −1.2%**）；测试代码合计 19,469 → 19,358 行（**−111 行，约 −0.6%**）。
- 已切换为 `http.ServeContent`：单段/多段 Range、HEAD、条件请求和 200/206/416 由标准库负责；`io.NewSectionReader` 把 `remote.Reader` 适配为 `ReadSeeker`。
- 保留的产品边界：只允许 GET/HEAD、回环监听与 token 校验不变；空文件的任何 Range 仍返回带 `Content-Range: bytes */0` 的 416（避免标准库在空文件后缀范围上的异常响应）；远端读失败或提前 EOF 仍中止响应并通知错误回调，但不会在请求/Token 已取消时误报。
- 已接受的标准库行为：合法多段 Range 返回 `206 multipart/byteranges`；无效 Range 在语法错误时不带自定义 `Cache-Control` / `Content-Range`，响应正文为标准库文案；无效 Range 仍会为该请求打开并立即关闭远端句柄，但不会读取文件数据；大小写、空白、整数溢出等异常范围按标准库规则处理（更严格）。
- 验证通过：`go test -count=1 ./...`、`go test -count=10 ./internal/stream`、`go vet ./...`、`go tool mygo vet ./...`、`go build ./...`。未运行 `-race`（本机无可用 C 编译器）。
- P2（rclone）和 P3（原子写、文本读取、下载循环等）未实施：P2 只减少非产品工具代码且会改变现有验收夹具语义；P3 的收益不足以抵消风险。

## 9. 参考

- 标准库接口：`go doc net/http.ServeContent`（本机 Go 1.27.3）；源码 `net/http/fs.go` 中 `serveContent` / `parseRange`。
- `github.com/google/renameio/v2` README：Windows 不导出函数。
- `github.com/natefinch/atomic` v1.0.1：`atomic.go`、`file_windows.go`。
- `github.com/skeema/knownhosts` v1.3.3：`WriteKnownHost`、`IsHostUnknown` / `IsHostKeyChanged`。
- rclone 官方文档：[rclone serve sftp](https://rclone.org/commands/rclone_serve_sftp/)。
- `github.com/pkg/sftp` v1.13.13：`server.go`、`server_windows.go`、`request-server.go`。

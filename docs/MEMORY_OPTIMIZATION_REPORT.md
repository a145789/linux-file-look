# 内存优化审计报告

审计对象：`b3b9f07`（`docs: align behavior and verification with latest features`）上的最终源码。
审计范围：只读，不修改生产代码或测试；本文件是唯一新增文件。

## 1. 结论摘要

这个应用没有发现“关窗后泄漏”一类的主路径 bug：查看器、预检探针、标签页、流 token 的注册表都会在 `Close`/`cancel` 时删除或置空，选取、排序、通知、日志也各有上限或会落盘。真正值得挖掘的是**放大倍数**和**瞬时峰值**，集中在四处：

1. **批量“在新窗口预览所选”没有并发上限**：选中 N 个普通文件会同时启动 N 个读取/解析任务，图片和视频查看窗则是同步创建后各自在后台并行解码。单个 256 KiB 普通文本约分配 1.0 MiB；单个 256 KiB 富样式 Markdown 约分配 11 MiB、畸形样式可达 118 MiB；单张 1 亿像素图片解码约 381.5 MiB。N 个并发时这些数字直接相乘。（实测，见 §4 P0-1、P0-2、P1-1）
2. **图片的“64 MiB 上限”限制的是压缩字节，不是解码后内存**：`ImageMaxPixels = 100_000_000`，转成 RGBA 即约 400 MB/查看窗，且每个查看窗独立、无全局预算；带 alpha 的 PNG（解码为 `*image.NRGBA`）和 JPEG（`*image.YCbCr`）还要在 `ui.NewBitmap` 时再复制一份 4 B/像素的 RGBA，峰值翻倍。这次转换发生在 UI 线程的 `finish` 里。（实测，见 §4 P0-2）
3. **Markdown 预览把原文和解析结果同时常驻**：`PreviewModel.Text` 无条件保存 256 KiB 原文，而 UI 对非空 Markdown 只用 `MarkdownText`；解析后的 `richtext.Text` 内部 rope 又复制一份明文。256 KiB 常规 Markdown 实测：解析瞬时分配 11 MiB、保留 2.9 MiB，再加原文 256 KiB；单段超多行内样式的 256 KiB 文档解析瞬时分配 118 MiB、保留 8.1 MiB，解析期间不可取消（`ParseMarkdown` 不接收 context）。（实测，见 §4 P1-1）
4. **SFTP 读路径每次都按调用方缓冲长度分配一份 scratch**：`fileReader.ReadAt` 里 `scratch := make([]byte, len(p))`。图片预览会把整个 `entry.Size`（最多 64 MiB）当作 `p` 传入，于是 64 MiB 图片在读到数据时同时存在调用方 64 MiB 缓冲 + sftpfs 64 MiB scratch；取消后 worker 仍持有这份 scratch 直到服务器回复。流媒体每次 `ServeContent` 的 32 KiB 拷贝也会各分配一份 32 KiB scratch。（代码推导 + 已有测试佐证；本轮未单独 benchmark，标为未实测）

按“收益 / 成本 / 风险”排序后的建议：先做**并发预算**（最小改动、封住最坏情况），再做**图片像素预算/按视口降采样**与**Markdown 释放原文、病态文档降级**，然后做**文本读取单缓冲**、**sftpfs scratch 复用/分块读**；目录/排序共享与纯文本虚拟化列为中期可选。**不建议**做最近关闭缓存、全局内容缓存、256 KiB 级 `sync.Pool` 或 arena。

## 2. 审计范围、环境与测量方法

- 环境：Windows，`go1.27.3 windows/amd64`，无 C 编译器，未使用 `-race`；测试全部在**系统临时目录的仓库副本**里进行（仓库本身只新增本报告）。
- 源码逐文件带行号阅读：`internal/preview/{classify,text,image}.go`、`internal/app/{preview,preview_open,app,download,quick_access,browser,navigation,pure}.go`、`internal/ui/{preview_text,preview_root,preview,preview_image,preview_controller,notifications,shell_filelist,shell_quickaccess,shell,shell_menu,tabs,windows}.go`、`internal/stream/stream.go`、`internal/remote/sftpfs/{reader,sftpfs}.go`，以及 MyGo v1.0.0-beta.14 的 `ui/bitmap.go`、`internal/scene/scene.go`、`ui/richtext/{text,document,editor,layout,markdown_parse}.go`、`internal/rope/rope.go`、`ui/toast.go`、`internal/reactive/{set,signal}.go`、`ui/image.go`、`ui/text.go`、`ui/tester.go`（只读）。
- 测量方法：在临时副本新建仅测试用的包 `internal/memaudit`，对纯函数用 `runtime.MemStats.TotalAlloc` 差值除以迭代次数得到“每操作分配字节”（含全部临时分配），`testing.AllocsPerRun` 得到分配次数，`runtime.GC()` 三次后读 `HeapAlloc` 差值得到“保留字节”。真实预览链路在正式代码之外没有改动。
- 数值含义：
  - **每操作分配（B/op）**：一次调用期间新分配的全部分配之和（包括马上就会变成垃圾的临时缓冲），影响 GC 频率与瞬时峰值；
  - **保留（held）**：对象仍被引用、GC 后仍占用的堆字节，影响常驻内存；
  - 均为 Go 堆字节，不含 GPU 纹理/驱动内存。
- 局限（重要）：
  - 未运行真实 GUI 与 GPU 渲染，**GPU 侧纹理副本未测**；`ui.Bitmap` 的 `levels`（按显示比例逐级减半）只在真实绘制小图时创建，本轮仅有代码依据。
  - 曾尝试用 `ui.Tester` 测 256 KiB 纯文本 / Markdown 编辑器 / 图片在 Tester 中的保留量，但 `HeapAlloc` 差值被 GC 噪声与残留引用干扰（出现 256 KiB 文本 ~20 MiB、不同用例互相污染等明显不可信的结果），**该组数据已弃用**，报告中凡涉及 UI layout/level 的数字都标为“估算（未实测）”。
  - 未单独测量 stream HTTP 请求、sftpfs `ReadAt` scratch、浏览器 selection 清理后的容量保留，均标为“未实测/估算”并给出推导依据。

## 3. 内存版图：谁在什么时候持有多少

| 持有者 | 内容 | 生命周期 | 量级与性质 |
|---|---|---|---|
| `Viewer.Preview`（`app/preview.go:63-76`, `ui.NewSignal` 仅保存最新模型） | `*PreviewModel`：`Text`、`MarkdownText *richtext.Text`、`Image *ui.Bitmap` | 查看窗打开期间；`Close()` 从 `a.viewers`/`a.viewerByPath` 删除并撤销 token（`preview.go:193-216`） | 文本 ≤256 KiB；Markdown 额外解析体（实测 256 KiB 源可留 2.9–24 MiB）；图片 RGBA 像素最大 ~400 MB + 可能再复制一份 |
| 后台任务 `runPreviewTask`（`preview.go:334-374`） | `buf`（图片=文件大小）、解码图、文本 content/sniff 缓冲、解析中间体 | 单次读取/解析期间，结果交付 UI 后释放 | 瞬时；单图峰值约为 文件大小 + 解码图 + RGBA（+ sftpfs scratch） |
| `previewProbe` / `previewTaskResult`（`preview_open.go:16-48, 164-180`） | 读取结果 + 解析结果；listener 列表 | 预检完成、结果交付查看窗后从 map 删除并清空 listeners（`preview_open.go:185-249`） | 不累积；但同一批 N 个文件 = N 个并发任务 |
| `BrowserTab`（`browser.go:46-70`） | `allEntries`（全部条目）、`Entries`（过滤后的可见副本）、`Selected`、历史、`lastSelection` | 标签页存续；导航时替换 | 条目 96 B/个；10 万条 ≈ 9.16 MiB/份，实测可同时三份（allEntries + 可见 + 排序 memo） |
| MyGo `Table` 的 `sorted` memo（`shell_filelist.go:159-161`） | `app.SortEntries` 返回的新切片 | 随 `Entries` 或排序变化重算，memo 保留上一次结果 | 10 万条 ≈ 9.16 MiB |
| 查看窗 UI：`mgo.Text(text)` 或 `richtext.EditorBase(doc)`（`preview_text.go:27-31, 38-54, 59-89`） | 纯文本：节点字符串（共享 header）+ 该宽度的 layout；Markdown：Document（共享 `Text`，不复制正文）、全部段落的 `rowKey`、可见段落 layout | 随查看窗关闭释放 | 纯文本 layout 未实测；Markdown 每段 key 16 B + id 8 B，编辑器打开时还会建 `where` map |
| `stream.Service.active`（`stream.go:86-93`） | 每 token 的 fs/path/size/ctx | 查看器持有 token 期间 | 极小；每个 HTTP 请求另开 reader 与缓冲 |
| `sftpfs.fileReader`（`reader.go:19-32`） | 一个 SFTP 句柄、`closeSignal`、进行中的 scratch + worker | 读取器关闭后，worker 直到服务器回复才退出并释放 scratch | 每次调用 scratch=len(p) + goroutine + 无缓冲 channel |
| 每窗口 toast（`notifications.go:34-74`；MyGo `toast.go`） | 未过期的 toast 列表；相同文案按 ID 替换 | 5 秒超时；悬停/聚焦会暂停计时 | 一般有界；悬停期间可积累（见 P2-3） |
| Quick Access / 配置 / 通知历史 / 日志 / 剪贴板 | 固定路径切片、单个最新 Notice、日志文件、系统剪贴板 | 配置常驻、Notice 只留最新一条、日志落盘 | 用户驱动、每项几十字节，可忽略 |

关闭路径核对：`Viewer.Close` 取消读取、撤销流 token、从两个 map 删除并回调（`preview.go:193-216`）；查看窗根视图清理时先 `forgetViewer`、`ctrl.Close()`、`v.Close()`（`preview_root.go:21-27`，`windows.go:307-328`）；`previewController.Close` 停止并关闭播放器（`preview_controller.go:160-167`）。`PreviewModel` 被信号替换后旧模型即可回收；关闭后若外部仍持有 `*Viewer`，其最后的 `PreviewModel` 也会随之存活——这是调用方持有，不是泄漏。批量预检结束后 `probe.listeners` 已置空，`batch.listeners` 虽未置空但 batch 只被 listener 反向引用，正常完成后整环不可达，可被 GC 回收（`preview_open.go:201-202, 385-404`）。

## 4. 值得优先做

### P0-1　给预览任务加并发/内存预算（批量“在新窗口预览所选”）

**问题与证据**

- `OpenPreviewEntriesForTab` 对选中的每个普通文件调用 `requestPreview`（`preview_open.go:72-103`），文本候选各自 `startPreviewProbe` 启动 goroutine（`preview_open.go:140-180`），图片/视频候选直接 `openImmediateViewer` → `v.reload(false)` → 各自后台 goroutine（`preview.go:138-145, 269-331`）。全程没有信号量、队列或全局预算。
- 入口：右键“在新窗口预览所选（N 个）”（`shell_menu.go:110-114`），N 可以是“全选”整个目录的普通文件。
- 每个探针都会完整读取并（对 `.md` 等）解析一次；`runPreviewTask` 只检查取消，不限制并发（`preview.go:334-374`）。图片查看窗则同时解码、同时转 RGBA（`preview.go:341-354, 459-476`）。
- 取消不可中断解析：`ParseMarkdown` 是纯函数、不接收 context，调用前后各检查一次 `ctx.Err()`（`preview.go:361-371`），一旦进入解析必须做完。

**量级（实测，单任务）**

| 单个文件 | 每操作分配 | GC 后保留 | 耗时 |
|---|---|---|---|
| 256 KiB 普通文本（`preview.ReadText`） | 1032.1 KiB，8 次分配 | 266 KiB | 0.34 ms |
| 256 KiB Markdown（常规：标题/段落/列表/代码块/表格，5633 段） | 11018.4 KiB，4774 次分配 | 2917.3 KiB（解析体，不含原文） | 7.5 ms |
| 256 KiB Markdown（单段密集行内样式） | 118268.8 KiB | 8136.2 KiB | 33.1 ms |
| 256 KiB Markdown（约 8.7 万个单字符段落） | 151998.6 KiB | 24980.6 KiB | 57.2 ms |
| 10000×10000 RGBA PNG（压缩仅 1.98 MiB） | 解码 381.59 MiB | 381.48 MiB | 解码约数秒内（单次测试合计 5.4 s 含 5 张图与生成） |

因此“全选 100 个 256 KiB 文本 / Markdown 再预览所选”瞬时分配可达 **100 MiB～15 GiB**（按上表外推，未实测该场景）；图片更重：每个查看窗常驻 ~381 MiB，若选 10 张这样的图片，解码与最终位图合计可达数 GiB，足以在普通机器上 OOM。叠加 P0-2 的 2× 峰值会更糟。

**预期收益**：把最坏情况从“N × 单文件峰值”降为“K × 单文件峰值 + 队列”，K 取 2～4 即可把批量预览峰值压到原来的 2%～4%；不改变“每个文件最终各开一个查看窗”的语义。

**改造方案**

- 在 `App` 上增加一个带容量 `previewSlots chan struct{}`（例如容量 2；图片解码槽位单独再用容量 1～2 的信号量），`runPreviewTask` 开始前获取、结束后释放；获取时也要 `select` 上下文取消。`startPreviewProbe` 的 goroutine 改为“排队—获取槽位—执行”，UI 线程不做阻塞等待。
- 或统一成一个 `previewScheduler`：FIFO 队列 + 固定 worker 数（2～4），探针/图片/文本共用；取消时从队列移除或在出队前检查 context。这样“先选中的先打开”的顺序仍然稳定，只是窗口出现得慢一些。
- 解析前增加“病态文档”判定：段落数/行内片段数超过阈值（见 P1-1）直接按纯文本交付，不再构建 rich text。
- 可选：批量场景（`batch != nil`）用更小并发（如 1～2），单文件交互式预览不受影响。

**成本/风险**：工作量中（约 1 个文件 + 测试）；风险是引入排队后大文件会延迟打开、需要保证 `viewerOpened` 顺序/取消清理与 `Shutdown` 的 `background.Wait()` 不挂起（排队中的任务也必须在取消后立刻退出）。不要用“批量超过 N 个就拒绝”来替代限流，那会破坏功能语义。

**验证测试**：`internal/app` 下用带阻塞的 fake reader（现成 `fakeFS.setReaderHook`）同时选中 K 个文本 + M 张图片，断言同时处于读取/解码状态的任务数 ≤ 容量且全部最终打开；`OpenPreviewEntriesForTab` 后立即关 tab/断连，断言没有遗留探针/查看窗，`background.Wait()` 在超时内完成；`go tool mygo vet .` 与 `CGO_ENABLED=0 go test ./...`。

### P0-2　图片预览的像素上限与主线程 RGBA 转换

**问题与证据**

- `ImageMaxBytes = 64 MiB` 只检查输入压缩字节数（`internal/preview/image.go:17-23, 53-58`），实际解码上限是 `ImageMaxPixels = 100_000_000`、`ImageMaxSide = 16384`（`image.go:62-79, 102-130`）。100 M 像素 × 4 B = 400 MB，这是**每个查看窗**的常驻下界。
- `runPreviewTask` 先 `buf := make([]byte, entry.Size)` 读入整文件，再 `preview.DecodeImage(buf)`（`preview.go:341-354`）；解码图与 `buf` 在解码期间同时存活。
- `finish` 在 **UI 线程**上调用 `ui.NewBitmap(result.image.Image)`（`preview.go:459-476`）。MyGo 的 `NewBitmap` → `scene.NewImage(img)`（`mygo/ui/image.go:66-69`，`internal/scene/scene.go:598-607`）：只有 `*image.RGBA` 且无 stride 间隙时零拷贝复用 `Pix`；`*image.NRGBA`（带 alpha 的 PNG）、`*image.YCbCr`（JPEG）、`*image.Paletted`（GIF）等都会 `image.NewRGBA` 后 `draw.Draw` 整图转换，即在 UI 线程上做 O(像素) 的拷贝，并让解码图与 RGBA 在转换期间同时存在。`NewBitmap` 只保留解码图的弱引用（`mygo/ui/bitmap.go:19-60`），转换完成后解码图可被 GC 回收。
- 每个查看窗独立，没有全局图片内存预算；`OpenViewer` 可开任意多个并存查看窗（`preview.go:58-62`）。

**量级（实测：解码类型 / 分配 / 保留）**

| 输入（由审计程序生成） | 解码结果类型 | `DecodeImage` 每操作分配 | 解码后保留 | `ui.NewBitmap` 分配 | 说明 |
|---|---|---|---|---|---|
| 1024×1024 不透明 PNG（20 KiB） | `*image.RGBA` | 4.06 MiB | 4.00 MiB | 0 | 零拷贝复用 `Pix` |
| 4096×4096 不透明 PNG（0.34 MiB） | `*image.RGBA` | 64.08 MiB | 64.00 MiB | 0 | 同上 |
| 4096×4096 带 alpha PNG（0.48 MiB） | `*image.NRGBA` | 64.09 MiB | 64.00 MiB | 64.00 MiB | 转换期间 128 MiB，之后位图 64 MiB |
| 6000×4000 JPEG（1.12 MiB） | `*image.YCbCr` | 34.37 MiB | 34.34 MiB | 91.56 MiB | 转换期间 125.9 MiB，之后位图 91.56 MiB |
| 10000×10000 不透明 PNG（1.98 MiB） | `*image.RGBA` | 381.59 MiB | 381.48 MiB | 0 | 常驻 ~381.5 MiB，仅 1.98 MiB 压缩数据 |

即：**压缩文件 1.98 MiB 就能换来 381.5 MiB 常驻**（100 MP × 4 B = 400,000,000 B = 381.47 MiB）。再叠加 `runPreviewTask` 里的 `buf`（≤64 MiB）与 sftpfs scratch（≤64 MiB，见 P1-2），单张图片的瞬时峰值约为 64 + 381.5（或带 alpha 时 381.5+381.5）+ sftpfs scratch。MyGo 绘制时还会按显示比例生成 `levels`（每个是上一级 1/2 边长，合计约原图 1/3 的像素；`mygo/ui/bitmap.go:318-357`），估算再加 ~127 MiB（未实测，依赖实际绘制与尺寸）。GPU 纹理副本未测。

**预期收益**：若预览按查看窗实际可显示尺寸降采样（窗口约 900×660，2× DPI 也只需约 1800×1320 ≈ 9.5 MB），一张 100 MP 图片的常驻内存可从 ~381 MiB 降到 ~10 MiB 量级（约 40×），转换耗时也从 O(400 MB) 降到 O(10 MB)，同时消除主线程卡顿。代价是放大查看时清晰度下降，需要产品取舍。

**改造方案**

1. 在后台任务里、解码前用 `image.DecodeConfig`（已有 `decodeConfigSafely`）拿到声明尺寸，计算预览目标边长（由当前窗口/显示器 DPI 决定，亦可保守取 2048 或 4096 像素）。超限时用降采样解码：
   - JPEG：可考虑 `image/jpeg` 的 `Decode` 后缩放，或在解码后立刻缩放到目标 `image.RGBA` 并只把缩放结果交给 `ui.NewBitmap`；缩放用 `golang.org/x/image/draw` 的 `ApproxBiLinear`/`CatmullRom`（已是间接依赖 `golang.org/x/image`）。
   - PNG 等：`DecodeImage` 可保留全尺寸解码上限检查，但在返回前缩小；或引入第三方/自写按比例解码（成本高，先不做）。
   - 若暂不做降采样，至少把 `ui.NewBitmap` 的转换移到后台 goroutine，完成后只把 `*ui.Bitmap` 交给 UI 线程；后台转换与解码图仍会短暂双份，但不再阻塞 UI。
2. 把 `ImageMaxPixels` 降到更保守的值（例如 40 MP ≈ 160 MB RGBA）并保留 64 MiB 输入限制；同时增加**全应用图片预算**（按位图像素数计，例如在途 + 常驻 ≤ 200 MP，超出时对批量预览排队或在打开新图后不再并发解码），并明确向用户提示“图片过大，已降采样/无法预览”。
3. 读取侧不要整文件进内存再解码：可把 `io.ReaderAt` 包成 `io.Reader` 直接喂给 `image.Decode`（需要先 `DecodeConfig` 并保留 reader 重置能力），省掉 `buf` 的 ≤64 MiB；或者至少让 `buf` 在解码返回后立刻置空。
4. 可选：对已显示过的位图调用 `ReleasePixels` 释放 CPU 像素，但 `NewBitmap` 是弱引用源、解码图已被回收时它没有 remake 可重建（`mygo/ui/bitmap.go:202-218`），因此必须先保留原始数据或改用 `ReleasePixelsWith`，不建议在没有真实 GPU 测量前做。

**成本/风险**：中～高（涉及解码策略、预览质量与跨平台一致性）。风险：降采样后放大失真、需要重新验证 EXIF 方向与各格式；`ui.NewBitmap` 移出 UI 线程后要确认 MyGo 对 `*Bitmap` 的创建线程无要求（文档要求在主线程绘制，未要求创建线程，需验证）。**验证**：`internal/preview/image_test.go` 的尺寸/格式上限用例、新增降采样尺寸与内存用例、`internal/ui` 图片查看测试；在真实 GUI 下用 pprof 对比 100 MP 图片打开前后堆。

### P1-1　Markdown：释放原文、限制解析放大、让取消有机会生效

**问题与证据**

- `finish` 对文本预览总是 `m.Text = text.Text`，随后若为 Markdown 再 `m.MarkdownText = result.markdown`（`preview.go:501-510`）。UI 端 `previewTextView` 只有在 `p.Markdown && p.MarkdownText != nil` 时才用解析结果，否则才用 `p.Text`（`preview_text.go:27-31`）——**非空 Markdown 的 `m.Text` 在 UI 上根本不读**。
- `ParseMarkdown(text.Text)` 的结果 `richtext.Text` 通过 `rope.Build(b.buf.String())` 持有明文副本（`mygo/ui/richtext/markdown_parse.go:22-35, 174-182`；`mygo/internal/rope/rope.go:204-235`：`Build` 明确“owning its bytes”，按 4 KiB 叶子复制）。`richtext.NewDocument(text)` 只是共享这个值，不复制（`mygo/ui/richtext/document.go:96-99`；实测新增保留 0.0 KiB，不计入）；编辑器挂载时按文档版本构造全部段落的 `rowKey`/`ids`（`editor.go:442-455`），只有可见段落才 layout（`layout.go:533-545`、虚拟列表），但 8.7 万段时 key 切片（16 B/项）≈1.4 MiB、ids（8 B/项）≈0.7 MiB，另有惰性 `where` map（`editor.go:457-467`），均为估算（未实测 UI 部分）。
- 解析内存放大的来源：`textBuilder` 的单段 run slab 在段落很长时不断成倍重建并复制已有 run（`markdown_parse.go:149-160`）；`Attributes` 含两个 string、一个指针、颜色等多个字段，`attrRun` 很大（≈128–160 B/run，估算）；段落结构、`seq` 和附件也各占空间。样式最密的单段文档因此出现 118 MiB 的瞬时分配。
- 解析在后台 goroutine 中执行（正确），但 `ParseMarkdown` 不感知 ctx：`runPreviewTask` 只能在解析前后检查取消（`preview.go:361-371`）。关闭查看窗/切换文件/断连不会中断一次 57 ms、分配 152 MiB 的解析。

**量级（实测，源均为 262144 字节，裁剪到 256 KiB）**

| 文档形态 | 解析后字符数 / 段落数 | 每操作分配 | GC 后保留（仅解析体） | 解析耗时 |
|---|---|---|---|---|
| `plain`：一整段纯文本无标记 | 262144 / 1 | 549.7 KiB，211 次 | 268.1 KiB | 0.42 ms |
| `prose`：标题+段落+列表+代码块+表格+引用+脚注 | 197578 / 5633 | 11018.4 KiB，4774 次 | 2917.3 KiB | 7.48 ms |
| `styled-inline`：单段交替 粗体/斜体/行内代码/链接/删除线（`**b**`、`*i*`、反引号包 c、`[l](url)`、`~~s~~` 后接空格） | 70849 / 1 | 118268.8 KiB，155 次 | 8136.2 KiB | 33.09 ms |
| `tiny-paras`：`a\n\n` 重复，约 8.7 万个单字符段落 | 174761 / 87381 | 151998.6 KiB，9102 次 | 24980.6 KiB | 57.17 ms |

（`plain` 的 268 KiB 保留 = rope 复制的一份明文 + 少量结构；`prose` 的 2.9 MiB 保留约为源文本的 11 倍；`tiny-paras` 的 24.4 MiB 约为 95 倍。加上 `PreviewModel.Text` 的 256 KiB 原文、Document 与编辑器状态，单窗常驻还要更高。）

**预期收益**：① 每打开一个 Markdown 查看窗立即省下 ≤256 KiB 原文（全部 Markdown 查看窗累计可达数 MiB～数十 MiB）；② 对病态文档直接按纯文本渲染，单次解析从 118–152 MiB 瞬时、8–24 MiB 保留降到接近 0（只留原文字符串与普通文本布局）；③ 给解析加“预算/分段”后可减少 GC 尖峰。

**改造方案**

- `finish`：当 `m.Markdown && m.MarkdownText != nil` 时不再把原文写入 `m.Text`（或先置空 `result.text.Text` 再赋值），需要“查看源码”时再按需重新读取。注意现有测试/调用方若用 `PreviewModel.Text` 断言 Markdown 原文需同步调整（先 grep 测试确认）。
- 病态文档降级：解析前用便宜的线性扫描统计行数/标记密度（例如换行数 > 5000，或 `*`/`_`/`` ` ``/`[` 等标记出现次数超过阈值），超过则跳过 `ParseMarkdown`，按纯文本交付（仍保留 256 KiB 截断与只读语义）。阈值应由实测确定，并写进测试。
- 解析预算/可取消：把解析拆成“解析块 → 转成 Text”两阶段并周期检查 ctx（需要 MyGo 暴露增量接口或在本项目内先做一个可取消的前置扫描，成本较高，可后做）；至少保证排队中的任务在开始解析前被取消（P0-1 的队列天然提供这一点）。
- 可选：为 `styled-inline` 这类极端文档在 `textBuilder` 侧预分配 run slab（预扫描标记数），或降低 `slabRuns`/改用 append（需上游 MyGo 改动，收益仅瞬时分配，不建议本项目先做）。

**成本/风险**：低～中。风险：改变 `PreviewModel.Text` 的契约可能影响“复制/查看源码”或测试；降级阈值过松会让富文本显示成纯文本，过紧则起不到保护作用。**验证**：`internal/app/preview_markdown_test.go`、`internal/ui/preview_text_ux_test.go` 及新增的病态文档用例（断言不调用/不保留解析体、仍显示原文）。

### P1-2　sftpfs `ReadAt` 的 scratch 与取消后 worker；stream 请求缓冲

**问题与证据**

- `fileReader.ReadAt` 每次调用都 `scratch := make([]byte, len(p))`，再起一个 goroutine 调 `file.ReadAt(scratch, off)`，结果通过无缓冲 channel 返回；调用方取消/关闭时立即返回，但 worker 仍持有 `scratch`、`done` 与 `file`，直到 `pkg/sftp` 的调用返回（`internal/remote/sftpfs/reader.go:131-215`，特别是 153-176）。正常路径下调用方还要 `copy(p, res.data[:n])`，即每次读取多一次全量拷贝。
- 取消语义本身是对的（有 `cancel_test.go` 覆盖：提前返回、不写调用方缓冲、共享 session 不受影响），这里谈的是内存放大与 GC 压力。
- 图片读取：`readAtFull(ctx, reader, buf)` 把整块 `buf`（= `entry.Size`，最多 64 MiB）反复作为 `p` 传给 `reader.ReadAt`（`preview.go:345-347, 376-404`）。第一次调用时 `len(p) = entry.Size`，于是 **sftpfs 再分配一份同样大的 scratch**；读取完成前 `buf` 与 scratch 同时存在（+64 MiB）。我的理解是 `pkg/sftp` 的 `File.ReadAt` 会用 32 KiB 包循环填满整个 `p`，所以这份 64 MiB 会一直持有到整次读取结束。
- 文本读取：`ReadText` 发起两次 `readAtPrefix`（8 KiB 嗅探 + 最多 248 KiB 余下部分，`preview/text.go:83-103`），经 sftpfs 时分别产生 8 KiB 与 248 KiB 的 scratch 与两次 goroutine。
- 流媒体：每个 HTTP 请求 `Open` 一个独立 reader（`stream.go:338-363`），`http.ServeContent` 通过 32 KiB 拷贝循环读取 `io.SectionReader`（`stream.go:386-392`）；按上条，每次 `ReadAt` 再分配 32 KiB scratch + goroutine + channel。缓冲不会随文件大小线性常驻（没有整文件缓冲，`SectionReader` 只是窗口），但持续播放期间有稳定的分配/GC 噪声；被取消的令牌在服务器回复前会留住最后一块 scratch。
- 未实测：本轮没有对 `fileReader.ReadAt`、stream 请求做 benchmark。按代码推导，每次 `ReadAt(p)` 的分配 ≈ `len(p)` + 一个 goroutine 栈（约 2–8 KiB 初始）+ `readResult`/channel 逃逸；256 KiB 文本预览经 sftpfs 的瞬时分配 = ReadText 的 1032 KiB + 256 KiB scratch ≈ 1.26 MiB（估算）。

**预期收益**：图片预览峰值直接减 64 MiB（对 100 MP 图约 -14%，对 10 MP JPEG 则可能 -50%）；流媒体每 32 KiB 一次 32 KiB 分配可消除，GC 次数明显下降；取消后不再无限积累新 scratch（上限 = 同时在途的读取数）。

**改造方案**

- 短期（低风险）：`fileReader` 持有一个可复用的 `scratch []byte`（懒分配，按最大需求扩容，上限如 1 MiB）。顺序读取时正常复用；当 `ReadAt` 因取消/关闭提前返回时，把该 scratch 的所有权交给 worker（worker 结束即丢弃，不还回 reader），reader 下次重新分配——这样既不会发生“worker 还在写、调用方缓冲已被复用”的数据竞争，也不会让一个卡死的服务器永久占住 reader 的唯一缓冲。这样只对“取消时仍有 in-flight 读”的情况多分配，正常路径零分配。
- 对大块读取：`readAtFull` 改成按 ≤256 KiB～1 MiB 的分块调用 `reader.ReadAt(buf[off:off+chunk], off)`，让 sftpfs 的 scratch 峰值与分块大小同阶；或新增 `ReadAtFull(ctx, r, buf)` 接口让 sftpfs 直接写入调用方缓冲（仅在确认调用方不会提前复用缓冲时）。同时把图片读取改成 `io.Reader` 流式解码（见 P0-2），彻底去掉 64 MiB `buf`。
- 取消积压：每个 reader 同时只允许一个 in-flight `ReadAt`（文件读取本来就是顺序的），这样单个 reader 最多留一份丢不掉的 scratch；如果未来允许多并发读，再加每 reader 的在途计数上限。不要因为“怕泄漏”而在取消时关闭共享 Client——那是现有测试明确保护的语义（`sftpfs/integration_cancel_test.go`）。
- 若考虑 `sync.Pool`：只对 ≤64 KiB 的缓冲使用，且只在 worker 真正结束后 `Put`；对大缓冲不要池化（GC 后仍常驻，等于用常驻换瞬时）。
- stream：`ServeContent` 的 32 KiB 缓冲来自 `net/http`，无法直接替换；可通过让 `fileReader` 复用 scratch（上条）消掉一半分配，并确保 `Revoke`/连接关闭时 reader 及时关闭以唤醒 worker。

**成本/风险**：中。风险：scratch 所有权转移写错会造成数据竞争或读入旧数据（需明确“取消后 scratch 只归 worker，绝不回池”）；分块读取会增加往返延迟（每块一次 SFTP 往返，256 KiB 文本可接受，图片可权衡块大小）；`pkg/sftp` 内部对同一 File 的并发安全性保持不变（`fileReader` 已用 `active` 计数与延迟关闭保护）。

**验证测试**：`internal/remote/sftpfs/cancel_test.go`（特别是 `TestReadAtEarlyReturnNeverWritesCallerBufferLater`、`TestReaderCancelDuringBlockedRead`）、新增“重复 ReadAt 稳态零分配/至多一次分配”的基准、`TestStream...` 全量与 `go test ./internal/remote/sftpfs ./internal/stream`；`-race` 在本机不可用，CI 有 C 编译器时应跑。

### P1-3　文本读取链路的多重分配（`ReadText` 单缓冲化）

**问题与证据**

`preview.ReadText`（`internal/preview/text.go:65-124`）：

1. 一开始就 `content := make([]byte, 0, int(contentLimit))`（≤256 KiB）——即使文件是二进制、只嗅探 8 KiB；
2. `readAtPrefix(r, 0, sniffWant)` 另分配 8 KiB 的 `first`，再 `append` 进 `content`；
3. `readAtPrefix(r, len(content), contentLimit-len(content))` 另分配最多 248 KiB 的 `rest`，再 `append`；
4. `bytes.ToValidUTF8(content, []byte("\uFFFD"))`：Go 1.27.3 的 `bytes.ToValidUTF8` 无条件 `make([]byte, 0, len(s)+len(replacement))` 并逐字节重建——**即使内容已是合法 UTF-8 也会整份复制**；
5. `string(bytes.ToValidUTF8(...))` 再复制一份成为最终的 string（`bytes` → `string` 转换总是复制）。

另外 `readAtPrefix` 对每个分块调用 `r.ReadAt`，合法但短读的 ReaderAt 会循环——不会额外分配，但会多次往返。

**量级（实测，`bytes.Reader` 作为 ReaderAt）**

| 输入 | 输出 | 每操作分配 | 分配次数 | 耗时 | GC 后保留 |
|---|---|---|---|---|---|
| 256 KiB 合法 ASCII 文本（含换行） | 262144 B | **1032.1 KiB** | 8 | 0.34 ms | 266 KiB（最终 string 一份） |
| 256 KiB 含 1/97 非法字节 | 267550 B（替换为 U+FFFD） | **1368.1 KiB** | 9 | 0.40 ms | 264 KiB |
| 256 KiB、偏移 100 处有 NUL（二进制） | 空，`Binary=true` | **264.0 KiB**（只读了 8 KiB） | 4 | 0.015 ms | 0 |
| 8 KiB 合法文本 | 8192 B | 33.3 KiB | 7 | 0.046 ms | 8 KiB |
| 空文件 | 空，`Empty=true` | 0 | 2 | ~0 | 0 |

解析：合法 256 KiB 文本的瞬时分配 ≈ 4× 内容（content 256 + first 8 + rest 248 + ToValidUTF8 256 + string 256 ≈ 1024 KiB）。这是每次预览都会发生的 GC 流量；在 P0-1 的批量场景中会被 N 倍放大。持续常驻只有最终 string 的 256 KiB，所以收益主要在**瞬时峰值与分配次数**。

**预期收益**：合法文本路径分配从 ~1032 KiB 降到 ~256–264 KiB（约 −75%），分配次数从 8 降到 2–3；二进制嗅探路径从 264 KiB 降到 ~8 KiB；256 KiB 文本读路径的峰值从 ~1 MiB 降到 ~256 KiB（不含 sftpfs scratch）。单次预览延迟也会略降（少一次 256 KiB 拷贝与一次分配）。

**改造方案（`internal/preview/text.go`）**

```go
buf := make([]byte, min(contentLimit, sniffWant)) // 8 KiB
first, err := readAt(buf, 0)                      // 直接读入 buf
if LooksBinary(first) { return TextResult{Binary: true, BytesRead: int64(len(first))}, nil }
buf = append(buf, make([]byte, contentLimit-int64(len(buf)))...) // 仅在确认是文本后才扩到 contentLimit
if len(first) == sniffWant && contentLimit > sniffWant {
    n, err := readFullAt(buf[len(first):], int64(len(first)))   // 直接读入最终缓冲，无 first/rest 额外分配
    buf = buf[:len(first)+n]
}
if !utf8.Valid(buf) { buf = bytes.ToValidUTF8(buf, []byte("\uFFFD")) } // 合法路径跳过复制
text := unsafe.String(unsafe.SliceData(buf), len(buf)) // 或 strings.Builder + Write，二者都需保证 buf 之后不再被修改
// buf 的 cap 必须等于 len（make 时按 len 而非 contentLimit），避免 string 持有超额容量
```

- 注意：未知大小且刚好读满 `TextLimit` 时，截断探测仍用 `[1]byte` 的 `r.ReadAt`；已知大小 > 上限时 `contentLimit` 直接取 `TextLimit`。
- 避免 `unsafe.String` 的替代方案：`strings.Builder`（`Grow(contentLimit)`，`Write(buf)`，`String()` 零拷贝）同样只分配一次。必须保证返回后没有人再写这块内存；`buf` 是函数局部变量且之后不再使用，安全。
- 若不想引入 unsafe：保留 `string(buf)` 拷贝，收益降为约 −50%（仍值得，因为消除了 `ToValidUTF8` 的整份复制与 `first/rest` 两份临时缓冲，并让二进制嗅探不再预分配 256 KiB）。

**成本/风险**：低。风险：截断判定、UTF-8 替换、短读/EOF 语义与未知大小探测必须保持现有测试行为（`internal/preview/text_test.go` 很全）；`unsafe.String` 需注释说明生命周期。**验证**：`go test ./internal/preview`、新增大文本基准（`-benchmem` 对比 1032 KiB → ~260 KiB）、`internal/app/preview_test.go`。

## 5. 中期可选

### P2-1　浏览器标签与大目录的重复切片 / 排序分配

**问题与证据**

- `BrowserTab` 同时持有 `allEntries`（服务器返回的全部条目）与 `Entries`（`FilterHidden` 的可见副本）（`navigation.go:302-305`，`browser.go:60-62`）；`FilterHidden` 即使 `showHidden == true` 也总是 `make([]remote.Entry, 0, len(entries))` 并逐项 append（`pure.go:156-165`）。
- `shellFileTable` 用 `mgo.NewMemoFunc` 包着 `app.SortEntries(tab.Entries.Get(), tab.SortOrder.Get())`（`shell_filelist.go:159-161`），`SortEntries` 每次复制一份再 `sort.SliceStable`（`pure.go:217-239`），memo 保留上一次的排序结果。因此 10 万条目稳定同时存在：`allEntries` + `Entries` + 排序结果 ≈ 3 × 9.16 MiB。
- 排序比较器 `compareNames` 每次比较都调用两次 `foldASCII`，后者 `b := []byte(s); ...; return string(b)`（`pure.go:173-188`）——**每次比较分配两份小写副本**。按 name 排序 10 万项（约 170 万次比较）产生大量短命垃圾；按 size/modified 排序只在相等时才走名字比较。
- 选区镜像：`shellListPane` 的 `WatchFunc` 每次选区变化都 `tab.Selected.Keys()`（复制）+ `slices.Sort`，`SyncSelection` 再 `sortedKeys(keys)`（再复制+排序）并保留为 `lastSelection`（`shell_filelist.go:29-35`，`navigation.go:334-345`，`pure.go:241-246`）。`ui.Set.Keys/PeekKeys` 每次都遍历 map 新建切片（`mygo/internal/reactive/set.go:56-68`）。全选 10 万项后每次增减一项都会产生 1.6 MiB 级临时切片（实测复制 10 万字符串键 = 1568 KiB/op；`sortedKeys` 是第二次同样大小的分配）；`lastSelection` 常驻 1.6 MiB。
- `applyHiddenFilter` 在关闭隐藏文件时还额外建 `visibleSet` map（`navigation.go:367-388`），刷新列表时同样（`navigation.go:308-321`）——瞬时、与 N 成正比。

**量级（实测：`remote.Entry` 大小 96 B）**

| 操作 | 1 万条目 | 10 万条目 |
|---|---|---|
| `FilterHidden(entries, true)`（全部保留） | 944.1 KiB/op | **9376.1 KiB/op** |
| `SortEntries(name, 升序)` | 1324.1 KiB/op | **13132.8 KiB/op** |
| `SortEntries(size, 降序)` | 944.2 KiB/op | 9376.2 KiB/op |
| 保留 `FilterHidden(true)` 结果 + 排序结果（GC 后） | 1.84 MiB | **18.31 MiB** |
| 复制 10 万个 selector 键（`strings` 切片） | 160.0 KiB/op | 1568.0 KiB/op |

加上 `allEntries` 本身的 9.16 MiB，一个 10 万条目的标签页在列表可见期间约 27.5 MiB 常驻（估算自上面三项；实际还包含远程 `List` 过程里的 `[]os.FileInfo` 与 `entries` 的瞬时两份，见下）。

**预期收益**：10 万条目录单标签节省约 9～18 MiB，并消除每次排序/刷新时 ~9–13 MiB 的瞬时分配；10 万项按名排序的 O(n log n) 小字符串垃圾基本消除。对一般目录（几百～几千项）收益是 KB～百 KB 级，属于“顺手做”，不是紧急项。

**改造方案**

- `FilterHidden`：当 `showHidden == true` 或没有任何隐藏项时直接返回原切片（调用方只读，不修改）；`navigation.go` 传入的 `entries` 不会被原地改写（排序在 `SortEntries` 里复制），需在注释中明确共享契约。
- `SortEntries`：不复制两次名字的小写副本——改为 `strings.ToLower` 一次预先算 key（需要保持“仅 ASCII A-Z 折叠”的语义，可写成 O(n) 的 key 切片，Schwartzian transform），或手写不分配的 ASCII 大小写无关比较；这样 10 万项 name 排序从 13.1 MiB 降到接近 9.4 MiB（仅输出切片），并减少比较耗时。
- `sorted` memo：可让 `SortEntries` 支持传入 scratch 复用同一块 `[]remote.Entry`（每次排序容量不变时零分配）；或直接对 `Entries` 的副本做一次原地排序并在同一个 memo 中复用输出切片。注意 memo 的 `slices.Equal` 仍会逐项比较，但不再分配。
- 选区：`SyncSelection` 不需要再排序/复制一份——`keys` 已经是排好序的新切片，可直接作为 `lastSelection`（或让 `Keys` 接受排序选项）；`ui.Set` 的 `Keys()` 无法避免一次复制（它是公共 API），至少去掉第二次。
- 关联：`sftpfs.List` 里 `infos []os.FileInfo` 与 `entries []remote.Entry` 在函数返回前同时存在（`sftpfs.go:384-393`），属瞬时 2 份；`ReadDirContext(context.Background(), …)` 的 worker 在调用方取消后还会继续收集完整目录（见 P2-2），大目录上这是“关闭标签后内存仍然上扬”的来源之一。

**成本/风险**：中。风险：共享切片可能被下游原地修改（须逐处确认只读），排序 key 折叠语义（仅 ASCII）不能变，现有测试 `pure_test.go`、`browser_test.go`、`navigation_test.go` 要覆盖。

**验证**：新增 10 万条目的基准（`-benchmem`）与排序等价性测试（与旧实现逐项比较）；`shell_test.go` 中选区/隐藏文件切换用例。

### P2-2　大目录 `List` 取消后的 worker 与页内副本

- `List` 的 worker 调用 `c.sftp.ReadDirContext(context.Background(), abs)`（`sftpfs.go:363-370`），故意不让 context 中断（注释说明：中途取消可能留下未关闭的 OPENDIR 句柄），因此取消只是让调用方提前返回并丢弃结果，worker 会一直把整个目录读完、拿到 `[]os.FileInfo` 后再发现 ctx 已取消并退出。服务端/网络慢、目录很大时，关闭标签页不会立刻释放这份在途内存；多次快速导航会叠加多个这样的 worker。连接断开时 `Client.Close` 关闭传输层才会让它们全部返回。
- 本次未测这条路径的真实内存/时序。按代码，内存 ≈ 目录条目数 ×（`os.FileInfo` 接口 + `*sftp.FileStat` + 名字字符串），1 万项估算几百 KiB～1 MiB 级（未实测）。
- 可选方案：每个 `Client` 维护一个“目录读取在途”上限（如 1～2 个），或在取消时不做任何事但记录并在结果到达时释放（现状已是释放）；进一步可以在 `Close` 外提供 `Interrupt` 关闭在途 OPENDIR 句柄——但可能影响共享 session，风险高。**建议保留现状**，仅在未来引入 P0-1 的统一调度时顺带限制并发 List 数。

### P2-3　通知/Toast、Quick Access、日志、剪贴板的有界性

- `App.Notice` 是单个信号，只保留最新一条（`app.go:475-492`），没有历史列表。`installNotices` 每个窗口一个订阅 + `seen` 序号；新窗口从当前序号开始，不重放旧通知（`notifications.go:47-73`）。
- 每个窗口的 `toaster` 列表包含所有**尚未过期**的 toast：默认 5 秒超时；ID 相同（kind+title+description）替换原卡片并重置计时；最多同时显示最新 3 条（`mygo/ui/toast.go:36-39, 155-159, 309-334`）。**悬停/焦点在 toast 上会暂停所有计时**（`toast.go:354-380`），此时若后台持续产生新通知（下载完成/失败、预览跳过等），列表会继续变长且不显示（只显示最新 3 条）。每条只有几十～几百字节且字符串与 `App.Notice` 共享，属“可被用户行为延长、但增长很慢”的小项；可加一个软上限（例如保留最近 50 条，超出丢最旧）作为防御，优先级低。
- 多浏览器窗口/查看窗会各自复制一条 toast 记录与通知 ID 字符串（标题/描述共享）；窗口数量通常个位数，可忽略。
- Quick Access：`publishQuickAccess` 每次都复制切片（`quick_access.go:24-39`）；`pin/unpin` 重建 map 与切片、写配置（`quick_access.go:47-127`）。每个路径只是 string header，数量由用户点击产生，极小；无需优化。
- 日志：生产入口用 `log.New(logFile, …)` 写文件（`main.go:86-88`），内存中不保留历史；测试中的 `lockedBuffer` 无界但仅测试。
- 剪贴板：`copySelectedPaths` 只临时 `strings.Join(paths, "\n")` 交给系统（`shell.go:170-180`），应用不持有；全选 10 万路径时临时字符串约数 MB，一次性，无需处理。
- 连接配置、profile 列表：`publishProfiles` 复制配置切片（`app.go:520-527`），规模为用户保存的连接数，可忽略。

**结论**：除 toast 在悬停暂停期间无软上限外，这些都已可接受，不建议为它们做池化/缓存。

### P2-4　查看窗与标签页的释放核对（以及一个小的进程级残留）

- 已核对：`Viewer.Close` 幂等，删除 `viewers`/`viewerByPath`，取消读取、撤销 token、清空 `cancel`/`token`（`preview.go:193-216`）；`reload` 取消旧任务并以 `req`/`gen` 拒绝迟到结果（`preview.go:253-258, 324-330`）；预检取消后 `probe.done` 阻止迟到结果创建查看窗（`preview_open.go:303-328`）；`previewController` 在预览模型变化时 `stopPlayer`（`preview_controller.go:73-131`），并在窗口清理时关闭（`preview_root.go:21-27`）。没有发现“关闭查看窗后仍被全局 map 持有”的路径。
- 小项：`windowManagers` 是包级 `sync.Map`（`windows.go:31, 35-50`），只在主窗口关闭的 `mainWindowClosed` 里 `Delete(m.a)`（`windows.go:374`）。`App.Shutdown` 本身不删除该条目；生产路径下主窗口清理会调用它，但嵌入/测试/非标准退出路径下 `*App` 与 manager、`m.viewers`/`m.browsers` 的 map 会残留到进程结束。每个 App 只有几百字节～几 KiB，且持有的窗口对象在关闭后多为 nil 引用；可在 `Shutdown`（或 viewer/browser 全部关闭后）清理，优先级很低。
- 已关闭的 `BrowserTab` 不显式清空 `allEntries`/`Entries`/`Selected`/历史（`browser.go:331-337` 只 `cancelWork`）：只要没有外部持有它，随窗口/标签列表一起被 GC；但“最后一个标签关闭后被新标签替换”的旧 tab、detach 后原窗口的旧 tab 列表都由 `Tabs.Set` 替换，无全局引用。若未来给标签加缓存/最近关闭，请勿把 `BrowserTab` 直接放进全局表，否则会连带保留整份目录。

### P2-5　纯文本 256 KiB 的 UI layout（未实测，仅代码依据）

- 纯文本预览把所有内容放进**单个** `mgo.Text`（`preview_text.go:38-54`），开启 `BreakAll(true)`、`Selectable()`，没有分段或虚拟化；MyGo 会为该文本节点在该宽度下缓存一份完整 layout（`mygo/ui/text.go:402-418` 的 `textCache`、`engine.shape`），并可能同时保留旧宽度/共享缓存的 layout。估算 256 KiB 文本的 shaping 结果（字形位置、换行、行盒）可能是文本体积的数倍（4～20 MiB 量级，**未实测**）；每次查看窗同时打开时线性增长。
- 收益不确定且需要真实 pprof 证实，不建议先做。若证实是大头：把纯文本按行切成块，用 `mgo.List` 只 layout 可见块（类似 MyGo richtext 的按段落虚拟化），或在超过阈值时降级为首屏 + “展开更多”。

## 6. 暂不建议 / 已可接受（“不要做什么”）

- **不要做最近关闭/LRU 内容缓存**：`Viewer.Close` 已经能释放全部引用；加缓存只会把“关闭即释放”变成常驻，且与“多个独立查看窗并存”的语义相冲。若需要“重新打开很快”，只缓存路径或窗口位置，不缓存内容。
- **不要做全局文本/解析/缩略图缓存**：没有证据表明重复打开同一文件是热点；当前同一路径的并发打开已用 `viewerByPath` 与 `previewPending` 合并（`preview_open.go:113-143`），批内重复路径由 `seen` 去重（`preview_open.go:87-100`）。
- **不要对 256 KiB 级缓冲使用 `sync.Pool`**：GC 周期内池中的大缓冲会被保留，等于用常驻内存换一点分配次数；只对 ≤64 KiB 的 scratch（且只在 worker 真正结束后放回）考虑池化。
- **不要用 arena / 大对象手写分配器**：这些对象跨 goroutine 且需长期存活在 UI 信号里，生命周期不受控；收益只在解析瞬时，远小于 P1-1 的“释放原文 + 病态降级”。
- **不要为了“省内存”把 `sftpfs.ReadAt` 的取消改成关闭共享 Client**：现有取消隔离是刚修复的正确性保证（`reader.go:45-68`、`sftpfs/integration_cancel_test.go`），会破坏其它查看窗/流。
- **不要降低文本 256 KiB 截断上限来代替优化**：它是产品语义；上面的优化只动临时副本。
- **不要在 `ui.Bitmap` 上贸然调用 `ReleasePixels`**：解码图只被弱引用、`buf` 也不保留，没有 remake 来源时像素会无法恢复；需要先设计可重建来源（或 `ReleasePixelsWith`），并在真实 GPU 路径测量后再做。
- **不要缓存 richtext 编辑器或 Document 的布局结果**：编辑器已经按可见段落 layout（`editor.go:226-244`），再缓存整篇会抵消虚拟化收益。

## 7. 推荐路线图

| 优先级 | 事项 | 预计收益 | 工作量 | 风险 | 主要验证 |
|---|---|---|---|---|---|
| **P0** | 预览任务并发/内存预算（全局预览信号量或固定 worker 队列，批量场景更小并发；取消要能移除排队任务） | 批量预览峰值从 N× 降为 K×（K≤4，约 −96% 最坏峰值）；不影响单文件打开 | 中（1 个 app 文件 + 测试） | 中：顺序延迟、取消/关闭清理、Shutdown 不挂起 | 阻塞 fake reader 并发计数测试；批量预览 + 关 tab/断连；`CGO_ENABLED=0 go test ./...` |
| **P0** | 图片像素预算：降采样到查看尺寸（或至少把 `NewBitmap` 移出 UI 线程）+ 更保守的像素上限 + 全应用图片内存预算 | 单张 100 MP 图常驻 381.5 MiB → ~10 MiB 量级（约 40×）；消除 UI 线程 400 MB 级拷贝卡顿 | 中～高 | 中：显示质量、EXIF 方向、各格式回归、线程要求 | `preview/image_test.go` 尺寸/格式；新增降采样用例；真实 GUI pprof 对比 |
| **P1** | Markdown：非空文档不再保留 `m.Text` 原文；病态文档（段落/run 数超阈值）降级纯文本；解析前预算检查 | 每窗 −≤256 KiB；病态文档解析 118–152 MiB 瞬时 / 8–24 MiB 保留 → 接近 0；常规文档 11 MiB 瞬时降至阈值内 | 低～中 | 低～中：`PreviewModel.Text` 契约、降级阈值、测试断言 | `preview_markdown_test.go` / `preview_text_ux_test.go` + 新增病态用例 |
| **P1** | `ReadText` 单缓冲：先 8 KiB 嗅探再扩到内容大小；合法 UTF-8 跳过 `ToValidUTF8`；`strings.Builder`/`unsafe.String` 零拷贝产出 string | 256 KiB 合法文本 1032 → ~260 KiB/op（−75%），分配 8 → 2–3 次；二进制嗅探 264 → ~8 KiB；保留仍 256 KiB | 低 | 低：截断/UTF-8/短读语义 | `internal/preview` 全量 + 新增基准 |
| **P1** | sftpfs：`fileReader` 复用 scratch（取消时所有权交给 worker）、大块读按 ≤1 MiB 分块、图片读取去整块 `buf`；stream 受益于 scratch 复用 | 图片预览峰值 −64 MiB；流媒体每 32 KiB 一次分配消除；取消后每 reader 至多一份在途 scratch | 中 | 中：所有权/数据竞争、分块延迟、共享 session 语义 | `sftpfs/cancel_test.go`、`stream_test.go`、基准；CI 跑 `-race` |
| **P2** | 大目录：`FilterHidden` 复用切片、排序预计算折叠键/复用输出缓冲、去掉 `SyncSelection` 第二次排序复制 | 10 万条目单标签省 9–18 MiB，排序瞬时 13.1 → ~9.4 MiB，消除每次比较的小字符串垃圾 | 中 | 中：只读共享契约、ASCII 折叠语义 | 10 万条基准 + `pure_test.go` / `browser_test.go` |
| **P2** | 纯文本 UI 分段虚拟化（需先用真实 pprof 证实） | 未实测，可能每窗省数 MiB～十几 MiB | 中～高 | 中：选择/复制/滚动/查找体验回归 | 真实 app pprof、Tester 交互测试 |
| **P3** | toast 悬停暂停期间加软上限；`windowManagers` 在 Shutdown 清理；`List` 并发上限 | 很小（KiB 级 + 防御性） | 低 | 低 | 通知/生命周期测试 |

**建议执行顺序**：P0 两项先做（并发预算改动最小、封顶最坏情况；图片降采样收益最大但需要产品确认清晰度取舍）→ P1 三项（Markdown 与 ReadText 都在 `internal/preview`/`internal/app`，可与 P0 并行；sftpfs scratch 可随后）→ P2 按真实 pprof 结果挑选。每项单独提交、单独回归，不要合成一个“大优化”提交。

## 8. 未验证假设与后续测量建议

1. **GPU / 渲染侧内存未测**：`ui.Bitmap` 的 GPU 纹理（Windows 上由 MyGo 的渲染器上传）、`levels` 半尺寸层级（估算 ≈ 原图 1/3 的像素）、`mgo.Image` 的纹理缓存等，未在真实窗口中测过。`ui.Tester` 的 `HeapAlloc` 结果被 GC 噪声与残留引用污染，本轮弃用。建议在真实应用里打开 1 张 24 MP JPEG 与 1 张 100 MP PNG，用 `pprof`/任务管理器记录打开后、绘制后、关闭后的工作集与堆。
2. **stream 请求级内存未测**：`ServeContent` 实际使用 32 KiB 拷贝缓冲的结论来自 `net/http` 实现；每请求稳态 ~数十 KiB、`ReadAt` 每次 32 KiB scratch 的结论未单独 benchmark。建议用 `stream.Handler()` + 假 FS 做 `httptest` GET（4 MiB、Range 请求）测 `B/op`，并并发多个 Range 请求观察峰值。
3. **sftpfs `ReadAt` scratch 未单独实测**：`scratch=len(p)+goroutine+channel` 的结论来自代码；建议用 `sftpfs` 包的 `testServer`/`memVFS` fixture 对 8 KiB、32 KiB、248 KiB、1 MiB `ReadAt` 做 `-benchmem`，并测取消后服务器延迟 200 ms 时 worker 持有的堆。
4. **纯文本 256 KiB 的 UI layout 占用未实测**，4–20 MiB 只是量级推测；Markdown 编辑器的 `rowKey`/`ids`/`where` 也是按结构大小估算（16 B/段 + 8 B/段 + map）。
5. **Go 1.27.3 的 `bytes.ToValidUTF8` 无条件分配**已查本机 GOROOT 源码并实测；未来 Go 版本若加入“已合法则返回原切片”的优化，P1-3 的对应收益会缩小（但单缓冲改造仍有效）。
6. **`ui.Set.Clear()` 是否保留 map 容量**未实测（Go 的 `clear(map)` 行为随运行时实现而异）；选中大量条目后清空/导航的常驻残留可能很小，未计入任何估算。
7. **上游依赖**：`ui.NewBitmap` 的转换线程要求、`richtext.EditorBase` 对超大段落（>4 KiB 单段会被 `layChunks` 分块，`layout.go:654-656`）的 layout 内存未测；本报告没有评价升级 MyGo 的收益。
8. 测量环境为 Windows 10/11 本地、32 GB 内存、Go 1.27.3、`CGO_ENABLED=0`；不同平台/架构/GOGC 下绝对值会变，倍数关系应保持。

## 9. 附录：benchmark 复现思路与关键输出

**方法**：把仓库复制到系统临时目录（不含 `.git`），在副本新建 `internal/memaudit/audit_test.go`（仅测试、不提交），导入 `linux-file-look/internal/preview`、`github.com/egoist/mygo/ui`、`.../ui/richtext`；为排序/过滤在副本加了三行导出包装（`app.SortEntries`/`app.FilterHidden`）。测量助手：

```go
func bench(fn func(b *testing.B), n int) benchResult {
    var bb testing.B; bb.N = n
    fn(&bb)                                  // warmup
    runtime.GC()
    runtime.ReadMemStats(&m0); t0 := time.Now(); fn(&bb); el := time.Since(t0); runtime.ReadMemStats(&m1)
    allocs := testing.AllocsPerRun(n, func() { var b2 testing.B; b2.N = 1; fn(&b2) })
    // B/op = (m1.TotalAlloc-m0.TotalAlloc)/n；ns/op = el/n
}
// 保留量：runtime.GC() 三次后读 HeapAlloc 差值，并保证被测对象仍被引用（runtime.KeepAlive / 全局 sink）
```

命令（在临时副本根目录）：

```
go test ./internal/memaudit/ -run 'TestAuditReadText|TestAuditMarkdownParse|TestAuditSortFilter|TestAuditDocumentNoCopy' -v -count=1
go test ./internal/memaudit/ -run 'TestAuditImagePipeline' -v -count=1
```

关键原始输出（节选）：

```
ReadText plain-256KiB           in= 262144 out= 262144 binary=false trunc=false calls=2 maxRead=253952 |  1032.1 KiB/op   8.0 allocs/op    340.5 us/op | held-after-GC delta=266.0 KiB
ReadText invalid-utf8-256KiB    in= 262144 out= 267550 binary=false trunc=false calls=2 maxRead=253952 |  1368.1 KiB/op   9.0 allocs/op    404.6 us/op | held-after-GC delta=264.0 KiB
ReadText nul-at-100-256KiB      in= 262144 out=      0 binary=true trunc=false calls=1 maxRead=8192 |   264.0 KiB/op   4.0 allocs/op     14.9 us/op | held-after-GC delta=0.0 KiB
ReadText plain-8KiB             in=   8192 out=   8192 binary=false trunc=false calls=1 maxRead=8192 |    33.3 KiB/op   7.0 allocs/op     46.4 us/op | held-after-GC delta=8.0 KiB

ParseMarkdown plain          src=262144 chars=262144 paras=1      |    549.7 KiB/op    211 allocs/op     0.42 ms/op | held-after-GC(only Text)=268.1 KiB
ParseMarkdown prose          src=262144 chars=197578 paras=5633   |  11018.4 KiB/op   4774 allocs/op     7.48 ms/op | held-after-GC(only Text)=2917.3 KiB
ParseMarkdown styled-inline  src=262144 chars=70849  paras=1      | 118268.8 KiB/op    155 allocs/op    33.09 ms/op | held-after-GC(only Text)=8136.2 KiB
ParseMarkdown tiny-paras     src=262143 chars=174761 paras=87381  | 151998.6 KiB/op   9102 allocs/op    57.17 ms/op | held-after-GC(only Text)=24980.6 KiB
NewDocument(parsed Text) marginal held=0.0 KiB (doc struct + shared rope, no text copy)

sizeof remote.Entry=96 bytes
N=10000  entries: retained after FilterHidden(true)+SortEntries=1.84 MiB | FilterHidden(true) 944.1 KiB/op, SortEntries(name asc) 1324.1 KiB/op, SortEntries(size desc) 944.2 KiB/op, copy Keys 160.0 KiB/op
N=100000 entries: retained after FilterHidden(true)+SortEntries=18.31 MiB | FilterHidden(true) 9376.1 KiB/op, SortEntries(name asc) 13132.8 KiB/op, SortEntries(size desc) 9376.2 KiB/op, copy Keys 1568.0 KiB/op

fixtures: png1K=0.02 MiB png4K=0.34 MiB pngAlpha4K=0.48 MiB png10K=1.98 MiB jpg6K=1.12 MiB
png-1024x1024          1024x1024 decoded=*image.RGBA  | DecodeImage totalAlloc=4.06 MiB held=4.00 MiB   | NewBitmap totalAlloc=0.00 MiB
png-4096x4096          4096x4096 decoded=*image.RGBA  | DecodeImage totalAlloc=64.08 MiB held=64.00 MiB | NewBitmap totalAlloc=0.00 MiB
png-alpha-4096x4096    4096x4096 decoded=*image.NRGBA | DecodeImage totalAlloc=64.09 MiB held=64.00 MiB | NewBitmap totalAlloc=64.00 MiB
jpg-6000x4000          6000x4000 decoded=*image.YCbCr | DecodeImage totalAlloc=34.37 MiB held=34.34 MiB | NewBitmap totalAlloc=91.56 MiB
png-10000x10000        10000x10000 decoded=*image.RGBA | DecodeImage totalAlloc=381.59 MiB held=381.48 MiB | NewBitmap totalAlloc=0.00 MiB
```

说明：上表图片行的 `held` 是在每次 `DecodeImage` 前后 GC 测得（保留解码结果）；`NewBitmap` 一列是新增分配量。带 alpha 的 4096² 图转换期间解码图（NRGBA，64 MiB）与新 RGBA（64 MiB）同时存活；JPEG 转换期间为 YCbCr 34.34 MiB + RGBA 91.56 MiB = 125.9 MiB。表格其余“稳态只保留位图”的数字来自同一轮测量的差值推算（`DecodeImage held + NewBitmap 分配`，再减去解码图），带 ±GC 噪声；10000² 的 381.48 MiB 与 100 MP×4 B 完全吻合，可信度最高。

未提交的临时文件：`internal/memaudit/audit_test.go`、`internal/ui/zz_audit_export.go` 只在临时副本中存在；仓库内仅新增本报告。`git diff --check` 已通过。

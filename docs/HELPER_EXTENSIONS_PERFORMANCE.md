# Helper 扩展阶段性能与内存记录

本记录只对应本次 `TASK_HELPER_EXTENSIONS.md` 的四个阶段；既有
`MEMORY_OPTIMIZATION_REPORT.md`、`SFTP_PREFETCH_BENCHMARK.md` 等历史报告未改写。

## 测量环境与边界

- 主机：Windows 11 x64（Intel Core Ultra 7 155H），Go `1.27.3`，Rust `1.98.1`。
- Rust helper 以锁定工具链离线 cross-build 为 `x86_64` / `aarch64`
  `unknown-linux-musl` 静态 ELF，并重新生成 SHA-256 manifest。
- 大图计时使用同一 Rust 源码在本机 Windows release 构建的独立一次性示例；
  Go 基准使用 `go test -bench`。示例未进入仓库。
- **本机不是 Linux，也没有真实广域网 RTT 仿真环境**：因此依赖 Linux 实机/真实
  双机的 RTT 吞吐、主浏览并发延迟、helper 进程 RSS 峰值、10,000 文件真实目录
  首屏与取消拖尾、真实播放器尾部 moov 起播往返没有伪造实测值；下表明确标注
  已实测、确定性测试断言与解析上界，交由 `.github/workflows/ci.yml` Ubuntu job
  与后续实机验收补齐。

## Phase 1 — ImagePreview

实测（一次性 Rust release 示例，输入为 4500×3500 伪随机不透明 RGB PNG）：

| 指标 | 数值 |
|---|---:|
| 源文件大小 | 47,257,173 B（约 45.1 MiB，满足 ≥16 MiB） |
| 源尺寸 | 4500 × 3500（15.75 Mpx） |
| 回传格式/尺寸 | JPEG，4096 × 3186（较难压缩的噪声图） |
| 回传编码大小 | 18,031,197 B（约 17.2 MiB） |
| 传输字节减少 | 61.8% |
| 本机 release 解码 + 缩小 + 编码耗时 | 2,289 ms |

Go 堆影响：helper 路径只把 4096 边 JPEG/PNG 编码结果读入 Windows 内存并在后台
解码为显示位图；不再拉取 64 MiB 原图并分配全尺寸 1 亿像素 RGBA。按既有
Go 图像路径模型，1 亿像素原图全解码约为 381 MiB 级 RGBA + 约 64 MiB 缩小图；
helper 输出避免这两项。**本机未采样 Go heap profile 峰值**，只记录编码结果大小
与协议测试（输出尺寸、原始宽高、摘要、无缩略图缓存写入均通过）。

## Phase 2 — ProbeRead

- 协议路径：1 次 `ProbeReadRequest`；helper 在同一 fd 内先读至多 8 KiB。
  二进制直接回 header-only `ProbeReadData`（`total_len=0`，零正文；实测集成
  测试确认 13 字节含 NUL 文件只传 28 B 头帧），文本最多 256 KiB 并优先 LZ4。
- 相对既有 SFTP 预检：通常为 `Open` + 8 KiB 嗅探 `ReadAt` + 后续至多 256 KiB
  `ReadAt`（≥3 个往返点）；helper 为 1 个请求/响应往返（正文压缩时按 65,516 B
  帧上限分片，由信用流控补充）。空文件、`.ts` 二进制转视频和预检合并语义保持。
- 本机 Go codec 基准（256 KiB 重复文本，压缩 + 严格解压，10 次迭代）：
  `297,900 ns/op`、`879.97 MB/s`、`532,492 B/op`、`2 allocs/op`。
- Rust 集成测试确认 300+ KiB 文本读满 256 KiB、`truncated` 为真、LZ4 压缩后
  回传并可由 Go 交叉向量解码；不可压缩/二进制输入不膨胀。未在真实 SSH 链路上
  计时批量 100 文本 + 二进制混合预检（本地原型/CI 可补）。

## Phase 3 — StreamRead

已实现并测试的确定性契约：

- 每流客户端初始信用 `4 MiB`，最多 2 条并发流（合计 `8 MiB` 窗口）；helper
  单流未消费信用硬上限 `8 MiB`。helper 读盘前先 `reserve(56 + 60 KiB)`，
  每流主循环待发事件账面上限 `128 KiB`，因此不会先读入整文件或大目录；
  流事件夹杂在交互事件之间，`Ping`/缩略图/预检/目录/媒体头不需要等待整条流完成。
- 60 KiB 原始块；整文件流首块试探 LZ4，若压缩后不小于原始大小的 90% 则首块及
  后续全部零开销透传（Rust 集成测试用 180 KiB 不可压缩数据断言后续块全为
  `codec=raw`，压缩率阈值与 10% 规则一致）。视频 Range 强制 raw。
- EOF 帧包含原始请求区间 SHA-256；Rust/Go 两端各自校验，下载/拖出在 `.part`
  写入端再次计算并核对摘要和字节数，然后才同步关闭并改名。
- 本地流取消测试：128 KiB 窗口读入 2 个 60 KiB 块后不再发送；`Cancel` 唤醒
  信用等待、关闭 fd，紧跟的 `Ping` 立即回 `Pong` 且随后静默。

**未在本机实测**（无 Linux 主机和 RTT 注入）：100 ms / 200 ms RTT 下吞吐、
压缩数据收益的具体百分比、主浏览切目录响应延迟、helper 进程峰值 RSS。
解析上的稳态吞吐上界（未计 SSH/磁盘开销，不是实测）：`4 MiB / RTT`，即
100 ms 时约 40 MiB/s、200 ms 时约 20 MiB/s；既有 SFTP 的
`32 KiB × 64 = 2 MiB / RTT` 对应约 20 / 10 MiB/s。helper 内存上界为协商信用
（实际在途约 4 MiB）+ 128 KiB 待发帧 + 60 KiB 读/压缩缓冲 + 约 32 B 原始摘要
状态，非 RSS 实测。

## Phase 4 — ListDir 与 VideoProbe

- `ListDir`：128 项/批；Rust 集成测试创建 300 个文件 + 子目录 + 隐藏文件，
  断言拆成 ≥3 批且最终 header-only `FINAL`，取消后在途批次允许已写出但 `Ping`
  到达后不再有任何拖尾帧。Go 基准（10,000 条目录项编码为 79 个批后完整解码）：
  `452,430 ns/op`、`670,080 B/op`、`10,079 allocs/op`（仅客户端 JSON-free
  二进制 codec CPU，不含 SSH/SFTP 与磁盘）。10,000 文件真实首屏/取消内存对比
  未在 Linux 实机实测；Linux 侧源码在每次 `readdir` 与逐项处检查取消并立即
  `closedir`，无 `pkg/sftp ReadDirContext` worker 拖尾。
- `VideoProbe`：MP4/MOV 仅扫描顶层 box 头，最多读 2 MiB `moov`；MKV/WebM
  最多读头 256 KiB。单元/集成测试覆盖：前部/尾部 moov、H.264/HEVC/Opus、
  VP9/Opus、未知/风险编码、损坏 box 边界、陈旧身份 `source_changed`。
- `moov` 预热：尾部且 ≤2 MiB 的 `moov` 只发 1 条 `StreamRead` 区间请求
  （非自适应），摘要校验后进入 4 项 / 8 MiB 的进程内预热表；`helperRangeReader`
  的覆盖范围 `ReadAt` 直接从内存返回，测试断言不触发远端 `OpenStream`。
  因此播放器对预热范围的重复 Range 请求为本地内存命中；未在真实 100/200 ms
  RTT 播放器上实测起播往返次数，仅验证了“1 次预取替换后续范围内远端 Range”
  的行为与上界。

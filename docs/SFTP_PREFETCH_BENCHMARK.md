# SFTP 读取粒度与预读基准记录

对应任务：`docs/TASK_SFTP_PREFETCH.md`。本文件只记录本轮实测与参数选择，不改变
`docs/MEMORY_OPTIMIZATION_REPORT.md` 的历史结论。

## 实现参数

- 下载（`internal/app/download.go`）：单次 `ReadAt` 最大 `512 KiB`，首次读取
  `64 KiB`（单独发出，避免与投机读竞争首进度延迟），最多 2 个读取在途
  （`2 x 512 KiB = 1 MiB` 缓冲）；已知大小按剩余字节截断尾块，读完已知字节后发
  `32 KiB` 尾部探测；短读（无错误）重同步并退回顺序读；进度仍按 100 ms / 1 MiB
  节流。
- 视频流（`internal/stream/prefetch.go`）：内容层单缓冲按需预读，单次最大
  `2 MiB`，首次及 Seek 后首次填充 `64 KiB`，之后按 2 MiB 分块；只读当前响应
  byte span 内的字节；全局预读缓冲预算 `16 MiB`，超出时降级为 `32 KiB` 基线直读
  （不占预算）；HEAD 不预留，请求结束/撤销/关闭时释放。
- 单路缓冲上限：下载 1 MiB，视频流 2 MiB（另加 `sftpfs` 每次 `ReadAt` 的等长
  scratch 与 `pkg/sftp` 并发包缓冲，均为有界瞬时值）；无后台预读 goroutine，
  不整文件读入内存，不关闭共享 SFTP 客户端。

## 方法

基准位于 `internal/remote/sftpfs/wan_bench_test.go`：

- 进程内真实 `x/crypto/ssh` + `pkg/sftp` 测试服务器，虚拟文件按 offset 生成
  字节（服务端不持有大文件切片）。
- 客户端通过回环 TCP 代理连接：每方向加 RTT/2 传播延迟与每方向 Mbps 令牌桶限速；
  代理包环在测量前预分配，减少对堆增量的干扰。
- 下载走真实 `internal/app` 下载路径（`StartDownload` + 信号/通知），视频流走真实
  `internal/stream` 服务 + HTTP 客户端。
- 每次测量前先做一次小文件/小请求预热，`runtime.GC()` 后记录基线；传输期间每
  5 ms 采样 `HeapAlloc` 取峰值增量，`TotalAlloc`/`Mallocs` 差值计分配字节/次数。
  峰值堆包含同进程测试服务器、代理与 Go GC 节奏，只作相对参考。
- 吞吐口径：`total = 字节数 / 总耗时`；`steady = (字节数 - 首字节前已交付字节) /
  (总耗时 - 首字节时间)`，即排除连接打开与首次小填充后的稳态。
- 基线为提交 `0937010`（改前）在相同代理与夹具下的测量；2 MiB 文件基线矩阵与
  新实现 2 MiB 矩阵同尺寸对比，8 MiB 矩阵用于确认稳态（基线受 RTT 限制，稳态吞吐
  与文件大小无关）。

复现命令（PowerShell / bash 均可，示例为 bash）：

```bash
# 2 MiB 全矩阵（50/100/200 ms RTT x 20/50/100 Mbps x download/stream）
LFL_WAN_SIZE=2MiB go test ./internal/remote/sftpfs -run '^$' -bench 'BenchmarkWANMatrix' -benchtime=1x -v
# 8 MiB 全矩阵
LFL_WAN_SIZE=8MiB go test ./internal/remote/sftpfs -run '^$' -bench 'BenchmarkWANMatrix' -benchtime=1x -v
# 小文件 / LAN
go test ./internal/remote/sftpfs -run '^$' -bench 'BenchmarkWANSmallAndLAN' -benchtime=1x -v
# 取消清理
go test ./internal/remote/sftpfs -run '^$' -bench 'BenchmarkWANCancelCleanup' -benchtime=1x -v
```

## 100 ms RTT 对比（2 MiB 文件，稳态吞吐）

| 操作 | 链路 | 基线 steady | 新实现 steady | 倍数 | 基线 total | 新实现 total |
|---|---|---|---|---|---|---|
| 下载 | 20 Mbps | 4.05 Mbps | 14.60 Mbps | 3.6x | 4.236 s | 1.343 s |
| 下载 | 50 Mbps | 4.58 Mbps | 31.19 Mbps | 6.8x | 3.764 s | 0.735 s |
| 下载 | 100 Mbps | 4.78 Mbps | 38.63 Mbps | 8.1x | 3.609 s | 0.630 s |
| 视频流 | 20 Mbps | 2.34 Mbps | 18.24 Mbps | 7.8x | 7.376 s | 1.146 s |
| 视频流 | 50 Mbps | 2.51 Mbps | 39.08 Mbps | 15.6x | 6.885 s | 0.640 s |
| 视频流 | 100 Mbps | 2.57 Mbps | 62.99 Mbps | 24.5x | 6.718 s | 0.473 s |

2 MiB 文件对下载偏小（首块与尾部探测占比高）；8 MiB 文件的 100 ms RTT 稳态为：

| 操作 | 链路 | 新实现 steady | 对 2 MiB 基线倍数 | 新实现 total | 新实现 TTFB |
|---|---|---|---|---|---|
| 下载 | 20 Mbps | 19.08 Mbps | 4.7x | 3.719 s | 230 ms |
| 下载 | 50 Mbps | 41.77 Mbps | 9.1x | 1.808 s | 214 ms |
| 下载 | 100 Mbps | 48.92 Mbps | 10.2x | 1.571 s | 210 ms |
| 视频流 | 20 Mbps | 17.89 Mbps | 7.6x | 3.971 s | 221 ms |
| 视频流 | 50 Mbps | 38.28 Mbps | 15.3x | 1.966 s | 213 ms |
| 视频流 | 100 Mbps | 61.21 Mbps | 23.8x | 1.303 s | 207 ms |

首字节（TTFB）：下载 2 MiB/8 MiB 在 100 ms RTT 下为 209–230 ms（基线
209–228 ms，基本持平）；视频流 2 MiB/8 MiB 为 207–228 ms（基线 201–215 ms，
首填 64 KiB 增加约 6–14 ms）。`total` 已排除连接打开与首次小填充。

## 8 MiB 全矩阵（新实现）

格式：steady Mbps / TTFB ms / total ms / peakHeap MiB / allocBytes / allocs。

| RTT | 链路 | 下载 | 视频流 |
|---|---|---|---|
| 50 ms | 20 Mbps | 19.27 / 129 / 3584 / 23.92 / 41.44M / 9869 | 18.88 / 128 / 3681 / 25.36 / 42.62M / 9568 |
| 50 ms | 50 Mbps | 47.53 / 114 / 1515 / 23.57 / 41.38M / 9562 | 43.31 / 113 / 1661 / 25.11 / 42.61M / 9503 |
| 50 ms | 100 Mbps | 77.13 / 108 / 972 / 22.61 / 41.37M / 9410 | 76.14 / 108 / 989 / 25.28 / 42.57M / 9066 |
| 100 ms | 20 Mbps | 19.08 / 230 / 3719 / 22.50 / 41.42M / 9761 | 17.89 / 221 / 3971 / 25.34 / 42.61M / 9619 |
| 100 ms | 50 Mbps | 41.77 / 214 / 1808 / 22.29 / 41.37M / 9537 | 38.28 / 213 / 1966 / 24.12 / 42.60M / 9522 |
| 100 ms | 100 Mbps | 48.92 / 210 / 1571 / 22.13 / 41.35M / 9509 | 61.21 / 207 / 1303 / 24.07 / 42.56M / 8978 |
| 200 ms | 20 Mbps | 18.35 / 429 / 4057 / 23.56 / 41.38M / 9688 | 16.14 / 428 / 4583 / 25.29 / 42.58M / 9269 |
| 200 ms | 50 Mbps | 26.65 / 413 / 2912 / 22.73 / 41.36M / 9508 | 31.22 / 412 / 2561 / 25.88 / 42.59M / 9360 |
| 200 ms | 100 Mbps | 30.16 / 408 / 2616 / 23.57 / 41.37M / 9370 | 39.70 / 406 / 2096 / 26.73 / 42.55M / 8936 |

基线 8 MiB 理论稳态（`64 KiB/(RTT+64KiB/BW)` 下载、`32 KiB/(RTT+32KiB/BW)` 视频流）
与 2 MiB 基线实测一致：100 ms 下约 4.0–4.8 Mbps（下载）/ 2.3–2.6 Mbps（视频流），
200 ms 下约 2.2–2.5 Mbps / 1.2–1.3 Mbps。200 ms 高带宽点受 `pkg/sftp` 单文件
最多 64 个并发 32 KiB 包（每 RTT 最多 2 MiB）与单缓冲顺序读的往返占比限制，
达不到 100 Mbps 线速，这是协议窗口上限，不是语义折中。

## 2 MiB 矩阵内存与分配（基线 vs 新实现）

| 操作 | 基线 peakHeap / allocBytes / allocs | 新实现 peakHeap / allocBytes / allocs |
|---|---|---|
| 下载（9 组范围） | 9.84–9.86 MiB / 10.32–10.34M / 2931–3156 | 10.67–10.71 MiB / 11.19–11.23M / 2462–2704 |
| 视频流（9 组范围） | 9.84–9.93 MiB / 10.40–10.42M / 2696–2902 | 11.88–11.91 MiB / 12.46–12.49M / 2376–2581 |

增量与缓冲上限吻合：下载约 +0.85 MiB（2 x 512 KiB 槽），视频流约 +2 MiB
（2 MiB 预读缓冲）；分配次数下降约 8%–20%，分配字节增量主要来自缓冲本身与
`sftpfs` 等长 scratch。

## 小文件与 LAN

| 场景 | 操作 | 基线 total / TTFB / steady / peakHeap / allocs | 新实现 total / TTFB / steady / peakHeap / allocs |
|---|---|---|---|
| 256 KiB，100 ms，20 Mbps | 下载 | 716 ms / 229 ms / 4.31 Mbps / 1.42 MiB / 573 | 422 ms / 229 ms / 8.13 Mbps / 1.79 MiB / 516 |
| 256 KiB，100 ms，20 Mbps | 视频流 | 1012 ms / 215 ms / 2.63 Mbps / 1.51 MiB / 550 | 409 ms / 229 ms / 11.47 Mbps / 1.76 MiB / 526 |
| 4 MiB，LAN（1 ms，不限速） | 下载 | 134 ms / 6 ms / 263 Mbps / 19.40 MiB / 4870 | 78 ms / 7 ms / 465 Mbps / 20.27 MiB / 4904 |
| 4 MiB，LAN（1 ms，不限速） | 视频流 | 276 ms / 4 ms / 123 Mbps / 14.90 MiB / 4578 | 32 ms / 4 ms / 1207 Mbps / 14.16 MiB / 5058 |

小文件总耗时明显下降，首字节与基线持平（视频流 +14 ms）；LAN 吞吐提升，首字节
最多 +1 ms，峰值堆变化在 ±0.9 MiB 内。

## 取消清理（64 MiB 文件，100 ms RTT，50 Mbps）

- 下载：`CancelDownload` 到取消通知、`.part` 删除、原目标保留、仍处于已连接状态
  耗时 2 ms。
- 视频流：取消 HTTP 请求到响应中止耗时 <1 ms（四舍五入为 0 s），共享 SFTP 会话
  随后 `Stat` 正常，预读预算归还为 0。

## 已知上限

- `pkg/sftp` 默认 `maxPacket=32 KiB`、单文件最多 64 个并发请求：单次 `ReadAt`
  超过 2 MiB 不会再增加并发包数。视频流 2 MiB 分块已触及该上限；下载按任务约束
  使用 512 KiB x 2 在途（共 32 个 32 KiB 包）。
- 高 RTT（200 ms）与 100 Mbps 线速下，单请求吞吐受每 RTT 最大 2 MiB 窗口与单缓冲
  往返占比限制，实测 30–40 Mbps（下载/视频流），高于基线的 2.2–2.5 / 1.2–1.3 Mbps
  一个数量级以上，但不承诺线速。
- 峰值堆采样包含同进程测试服务器、代理与 GC 节奏；实际产品进程的常驻增量受
  上述缓冲上限约束。

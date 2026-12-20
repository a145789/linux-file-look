# testsftp — Linux File Look 本地只读 SFTP 验收夹具

`tools/testsftp` 是开发/测试工具，不属于产品功能。它提供一个只监听
`127.0.0.1` 的 SSH/SFTP 服务，把本地 `-root` 目录以只读方式导出为虚拟 POSIX
根目录 `/`，用于在没有真实 Linux 主机时做真实 GUI/SFTP 手动验收。

## 构建

```powershell
$env:GOTOOLCHAIN='go1.27.3'
$env:GOPROXY='https://goproxy.cn,direct'
$env:GOSUMDB='sum.golang.google.cn'
go build -o .mygo\testsftp\testsftp.exe ./tools/testsftp
go build -o .mygo\testsftp\verify.exe ./tools/testsftp/cmd/verify
```

产物位于 `.mygo/testsftp/`（已在 `.gitignore` 中）：

- `.mygo/testsftp/testsftp.exe`：夹具 SFTP 服务与夹具初始化器。
- `.mygo/testsftp/verify.exe`：通过产品真实 `internal/remote/sftpfs.Dial`
  做的协议验证工具（另含原始 SSH/SFTP 写拒绝与主机密钥测试）。

## 初始化 / 刷新夹具

```powershell
.\.mygo\testsftp\testsftp.exe -init-fixtures
```

默认写入 `$env:TEMP\lfl-e2e\root`。该命令只重建夹具文件；`media\flower.mp4`
是从 `$env:TEMP\lfl-e2e\media\flower.mp4` 复制到 `root\home\viewer\media\flower.mp4`，
不会修改源文件（初始化时会对源文件复制前后做 SHA-256 校验）。

## 启动服务

```powershell
.\.mygo\testsftp\testsftp.exe -addr 127.0.0.1:18022 -host-key-file "$env:TEMP\lfl-e2e\host_key"
```

默认值即手动验收契约值，可省略：`-addr 127.0.0.1:18022`、`-root
$env:TEMP\lfl-e2e\root`、`-user viewer`、`-password viewer-pass`。

启动成功后 stdout 打印监听地址、root、virtual-home、user、认证方式、主机密钥
算法/指纹/来源，最后输出单独一行 `READY` 作为就绪标记。密码永远不打印。
连接/请求日志在 stderr，也不包含密码、口令或私钥内容。

### 参数

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-addr` | `127.0.0.1:18022` | 只接受 host 恰为 `127.0.0.1` 的 `host:port`；`0.0.0.0`、`localhost`、`::1` 等以退出码 2 拒绝。端口 0 可用于临时测试。 |
| `-root` | `$env:TEMP\lfl-e2e\root` | 本地目录，映射为虚拟 `/`。 |
| `-user` | `viewer` | 唯一允许登录的用户名。 |
| `-password` | `viewer-pass` | 密码认证口令；不会写入日志。 |
| `-host-key-file` | 空 | 空：每次启动生成随机 ed25519 主机密钥（用于测试主机密钥变化/mismatch）。指定路径：不存在则生成并写入 PEM，存在则复用（用于测试已知主机复用）。 |
| `-authorized-key` | 空 | 可选 OpenSSH `authorized_keys` 文件；启用公钥认证（密码认证仍启用）。支持多条公钥、空行与 `#` 注释；至少需一条有效公钥。 |
| `-init-fixtures` | false | 创建/刷新夹具后退出，不启动服务。 |
| `-quiet` | false | 丢弃 stderr 连接/请求日志（stdout 启动信息与 `READY` 保留）。 |

服务每个 TCP 连接、每个 session channel 独立 goroutine 并发处理；只接受
`session` channel 的 `sftp` subsystem。其他 channel 类型（如
`direct-tcpip`）、`exec`、`shell`、其他 subsystem、PTY 等 session 请求全部
拒绝。`Ctrl+C`（`os.Interrupt`）或 `SIGTERM` 通过 `signal.NotifyContext`
触发优雅关闭：关闭监听、关闭活动连接、等待所有 goroutine 退出。

## 验收账号与私钥

- 密码：用户名 `viewer`，密码 `viewer-pass`。
- 公钥认证（如服务启动时带
  `-authorized-key $env:TEMP\lfl-e2e\keys\authorized_keys`）：
  - 无口令私钥：`$env:TEMP\lfl-e2e\keys\viewer_ed25519`
  - 带口令私钥：`$env:TEMP\lfl-e2e\keys\viewer_ed25519_encrypted`，口令
    `viewer-key-pass`
  - 两者的公钥均已写入 `$env:TEMP\lfl-e2e\keys\authorized_keys`。

这些密钥只用于本地夹具，位于临时目录，不是产品资源。

## 夹具清单（默认 `$env:TEMP\lfl-e2e\root`）

`/home/viewer/`：

| 文件名 | 内容 / 用途 |
|---|---|
| `欢迎 日志.log` | 2723 B，UTF-8 中文多行日志（中文 + 空格文件名）。 |
| `notes.txt` | 多行笔记，最长行 205 列（>150），含 Tab 与中英文，用于横向滚动。 |
| `big.log` | 409606 B（>300 KiB），用于文本截断提示。 |
| `empty.txt` | 0 B 空文件。 |
| `binary.dat` | 2048 B 随机字节并含 NUL，未知扩展名用于二进制嗅探。 |
| `data.bin` | 1024 B 随机字节并含 NUL，已知二进制扩展名。 |
| `photo.png` | 有效 PNG，64x48，四色象限 + 中心方块，便于目视确认图片预览。 |
| `broken.jpg` | 72 B，以 JPEG SOI 开头但故意截断/损坏，用于损坏图片提示。 |
| `.hidden.txt` | 隐藏文本文件。 |
| `.bashrc` | 隐藏 bash 配置文本。 |
| `archive.zip` | 有效 ZIP（含 `readme.txt`），非空二进制。 |
| `中文 文件夹/说明.txt` | 中文 + 空格目录名，UTF-8 文本。 |
| `media/flower.mp4` | 从原 `media/flower.mp4` 复制的 H.264/AAC 样本；1128375 B，sha256 `0cd83d944a6ca7822b4a8306cecc60a36e859b041f6702c6a1ad9ead78924451`。若源文件不存在则跳过并在初始化输出中说明。 |

其他目录：

- `/docs/README.txt`、`/docs/sub/note.txt`
- `/var/log/app.log`
- `/home/viewer/link-to-docs` -> `/docs`、`/home/viewer/link-to-notes.txt` ->
  `/home/viewer/notes.txt`、`/home/viewer/broken-link` -> 不存在的
  `/home/viewer/missing-target-for-broken-link`：初始化时 best-effort 创建真实
  Windows 符号链接（使用相对目标）。若当前账户无
  `SeCreateSymbolicLinkPrivilege`/开发者模式，`os.Symlink` 会报
  `A required privilege is not held by the client`，此时三个链接全部跳过并在
  初始化输出列出 `symlinks skipped`。服务端已实现 lstat/跟随符号链接/Readlink
  的虚拟 POSIX 语义，但本机因操作系统权限未创建链接，相应 GUI 项应在有符号
  链接权限的环境补测。

## 验证

`verify.exe` 的默认 `-mode full` 会：

1. 删除并通过 `sftpfs.Dial` 密码认证连接，验证首次主机密钥确认、指纹/算法、
   `known_hosts` 保存；再次 `Dial` 不再询问；错误密码归类为
   `KindAuth` 且不询问主机密钥。
2. 验证 `RealPath(".") == "/home/viewer"`、`RealPath("/") == "/"`、
   `RealPath("..") == "/home"`、中文路径、原样拒绝反斜杠/盘符、`..` 不能逃逸
   出虚拟根。
3. 将 `/`、`/home/viewer`、`/home/viewer/中文 文件夹`、
   `/home/viewer/media`、`/docs`、`/docs/sub`、`/var/log` 的 `List` 结果与本地
   夹具逐一比对（条目数、名称、POSIX 路径、排序、类型、大小、符号链接 lstat
   语义），并确认隐藏文件在协议层可见。
4. 用 `sftpfs.Client.Stat` 验证目录/文件元数据与符号链接跟随语义（存在时）。
5. 用 `Open` + 多次 `ReadAt`（37 KiB+11 非对齐块）完整读取所有文本/二进制/
   PNG/ZIP/MP4 文件并逐字节或 SHA-256 比对；另测中段随机读、跨 EOF 短读、
   精确 EOF、负偏移、打开目录/不存在文件错误分类；解码 PNG 为 64x48、检查
   MP4 `ftyp` 签名、`big.log` >300 KiB、`notes.txt` 最长行 >=150 列。
6. 用原始 `x/crypto/ssh` + `pkg/sftp` 客户端尝试写操作：`Create`、带
   `O_WRONLY/O_RDWR/O_APPEND/O_TRUNC/O_CREATE` 的 `OpenFile`、`Mkdir`、
   `Remove`、`RemoveDirectory`、`Rename`、`PosixRename`、`Truncate`、`Chmod`、
   `Chtimes`、`Symlink`、`Link`，全部必须失败；对夹具整棵树做前后快照
   （内容 SHA-256、大小、符号链接、目录 mtime）确认无变化。
7. 用原始 SSH 验证 `direct-tcpip` channel、`exec`、`shell`、非 `sftp`
   subsystem 均被拒绝，之后 `sftpfs.Client` 仍可正常列目录。

可选 `-key-path <私钥> [-key-passphrase <口令>]` 会在 `full` 模式额外验证
`sftpfs.Dial` 公钥认证（需服务以 `-authorized-key` 启动）。

其他模式：

- `-mode trust`：不删除 `known_hosts`，要求 `Dial` 直接信任已保存主机密钥且
  询问次数为 0（用于同一 `-host-key-file` 重启后的复用验证）。
- `-mode mismatch`：不删除 `known_hosts`，要求 `Dial` 因主机密钥变化失败、
  归类 `KindHostKeyMismatch`、不弹询问、且 `known_hosts` 不被改写。

验证输出前缀 `[PASS]`/`[FAIL]`/`[SKIP]`，末尾 `SUMMARY` 与 `VERIFY OK`；
任何失败时退出码非零。`-root`、`-media-source`、`-known-hosts`、`-addr`、
`-user`、`-password` 可覆盖默认值。

## 虚拟文件系统与只读语义

- 服务端（`fs.go`）自行实现 `sftp.FileReader`、`sftp.FileWriter`、
  `sftp.FileCmder`、`sftp.FileLister`、`sftp.LstatFileLister`、
  `sftp.RealPathFileLister`、`sftp.ReadlinkFileLister`，挂到
  `sftp.NewRequestServer`。
- 远程路径一律是 POSIX：清理 `.`/`..`，按 `/` 分段，拒绝 NUL、`\`、`:`
  以及 Windows 尾随点/空格别名；再映射到 `-root` 下的物理路径并校验未越界。
- 符号链接由虚拟解析器逐段求值（最多 40 次），相对目标按虚拟父目录解析，
  绝对目标必须在虚拟根内；物理绝对路径目标仅当位于 `-root` 下才接受，且对外
  `Readlink`/`RealPath` 只返回虚拟 POSIX 路径，不泄露盘符。
- `RealPath` 跟随最终链接并要求目标存在；`Stat`/`List`/`Open` 跟随链接；
  `Lstat`/目录项报告链接本身；断链 `Stat` 返回 `ENOENT` 风格错误，客户端归类
  `KindNotExist`。
- 仅纯读打开（`Read` 且无 `Write/Append/Creat/Trunc/Excl`）交给 `os.Open`
  返回的 `*os.File`（支持 `ReadAt`/`Close`）；其他打开标志、所有写传输、
  所有写命令（含 `Setstat`、`Link`、`Symlink`、`PosixRename`、`Mkdir`、
  `Remove`、`Rmdir` 等）直接返回 `ErrSSHFxPermissionDenied`，不触碰 OS 文件。
- 不实现 `StatVFS`；不执行任何命令。

## 已知限制

- 本机 Windows 账户不允许 `CreateSymbolicLink`，故默认夹具未生成三个符号链接；
  虚拟符号链接解析逻辑因此未在本机获得真实 OS 链接的端到端覆盖（代码路径与
  GUI 符号链接验收项需在有权限环境补测）。
- Windows 文件系统不支持远程语义中合法的 `\`/`:` 文件名/ADS；本工具显式拒绝
  这类路径，不模拟它们。
- 虚拟家目录固定为 `/home/viewer`（与默认夹具和 `-user viewer` 对应）；修改
  `-user` 只改变认证用户名，不改变虚拟家目录。
- 公钥认证按公钥字节精确匹配 `authorized_keys` 中的普通公钥，未实现 SSH
  certificate 签发链验证；密码认证始终保留。
- 每次 SFTP 列表/Stat 都实时读取本地目录，不是快照；夹具是静态文件，无需
  一致性快照。
- `-host-key-file` 是未加密的测试私钥文件，仅用于本地临时目录；`verify.exe`
  的原始写拒绝探针使用 `ssh.InsecureIgnoreHostKey` 仅针对回环夹具，严格的
  `known_hosts` 验证由 `sftpfs.Dial` 路径单独覆盖。
- `-init-fixtures` 会覆盖 `-root` 下同名夹具文件；不要把它指向含重要数据的
  目录。

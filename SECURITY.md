# Security Policy

## 支持的版本

| 版本 | 安全修复 |
| --- | --- |
| 最新正式版（`v0.x` latest） | 支持 |
| 更早版本 | 请升级至最新版本 |

## 安全设计要点

- **默认只读**：主浏览、预览、下载和拖出路径仅调用只读 SFTP 操作；仅拖入上传、显式右键交互式 Shell 与按连接显式启用的可选 helper 例外。
- **严格主机密钥校验**：自有 `known_hosts` 首次未知需弹窗确认，变更或吊销直接拒绝，禁用 `InsecureIgnoreHostKey`。
- **凭据隔离**：密码与私钥口令仅存入 Windows 凭据管理器，绝不写入 `config.json` 或日志。
- **签名自动更新**：所有应用更新包与 delta 均经 Ed25519 签名校验（私钥仅保存于离线备份与 GitHub Actions Secret `MYGO_UPDATER_PRIVATE_KEY`），且新版本首次启动异常会自动回滚。

## 报告漏洞

如发现安全隐患，**请勿公开提交包含漏洞细节的 Issue**。请通过 GitHub Security Advisories 私下报告（Repository → Security → Report a vulnerability），我们会尽快排查并发布修复版本。

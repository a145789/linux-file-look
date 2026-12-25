# Contributing to Linux File Look

感谢参与贡献！详细工程约定与不变量请先阅读 [AGENTS.md](AGENTS.md)。

## 开发环境

- **Go**：`1.27.3+`（MyGo 锁定 `v1.0.0-beta.16`，请勿随意升级）
- **Rust**：`1.98.1`（仅 `helper/`，需安装 `x86_64-unknown-linux-musl` 与 `aarch64-unknown-linux-musl` target）
- **OS**：产品目标为 Windows x64；Linux 仅用于 Rust helper 单元测试与 Go `-race` 检查

## 常用命令

```powershell
$env:GOTOOLCHAIN = 'go1.27.3'
go test -count=1 ./... -timeout 240s
go vet ./...
go tool mygo vet ./...
pwsh -NoProfile -File .\helper\test.ps1
pwsh -NoProfile -File .\build.ps1 -SkipInstaller
```

## 分支与提交规范

- 建议从 `main` 创建独立 `git worktree` / 分支开发，使用 Conventional Commits（如 `feat:`、`fix:`、`refactor:`、`chore(release):`）。
- 提交 PR 前确保所有测试、`go vet` 与 `go tool mygo vet ./...` 零告警通过。

## 发版流程（维护者）

1. 在 `CHANGELOG.md` 的 `## [Unreleased]` 下整理变更记录。
2. 运行发版脚本（先 `-DryRun` 预览）：
   ```powershell
   pwsh -NoProfile -File .\scripts\release.ps1 -Version 0.2.0 -DryRun
   pwsh -NoProfile -File .\scripts\release.ps1 -Version 0.2.0 -Push
   ```
3. 推送 `v*.*.*` 标签后，GitHub Actions（`.github/workflows/release.yml`）会自动完成 Linux/Windows `-race` 验证、编译签名、打包校验并发布 GitHub Release（同时更新 `update-windows-amd64.json` 触发客户端更新）。

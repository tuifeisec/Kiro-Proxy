# GitHub Release 构建流程

项目使用 `.github/workflows/release.yml` 生成桌面版发行包并创建 GitHub Release。

## 发布一个新版本

1. 将要发布的代码合并到 `main`。
2. 打开仓库的 Actions，选择 **Build desktop release**，点击 **Run workflow**。
3. 在 `version` 中填写新的三段数字版本，例如 `2.0.6`，不要填写 `v` 前缀。
4. 等待测试、Windows x64、macOS Apple Silicon 和 macOS Intel 全部完成。
5. `publish` job 会汇总三个平台的 artifact，验证所有 `.sha256` 文件，然后创建 `v2.0.6` GitHub Release。

版本号会同时写入 Go 的 `/api/app-version`、Windows 文件资源、macOS bundle metadata、发行包名称和构建清单。

## 重试和版本规则

- 每个版本号只能发布一次。已有同名 Release 或 tag 时，发布 job 会拒绝覆盖。
- 构建失败不会创建 Release，可以修复代码后使用新的提交重新运行同一版本流程，前提是之前没有生成同名 Release 或 tag。
- 发布流程当前由 `workflow_dispatch` 触发，和 `codex-proxy-rs` 一样由维护者在 Actions 页面明确选择版本后执行。
- 流程会生成未签名的 Windows ZIP 和 ad-hoc 签名的 macOS ZIP。签名、公证和自动更新渠道不在当前流程内。

## 产物

每个 GitHub Release 包含三个平台 ZIP、对应的 `.sha256` 文件以及平台 manifest。manifest 记录版本、源码提交、架构和发行包摘要。

本地 Windows 构建仍可使用 `scripts/build-windows.ps1 -Version <version>`，它与 CI 使用相同的版本注入和发行包命名规则。

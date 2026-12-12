# Kuake CLI

[English](README.en.md) · [License](LICENSE)

夸克网盘文件管理 CLI 工具。

> 本仓库是 [zhangjingwei/kuake_cli](https://github.com/zhangjingwei/kuake_cli) 的**独立 fork**，版本号自 **v1.0** 起独立演进，构建产物见本仓库 [Releases](https://github.com/M-Ydc/kuake_cli/releases)。感谢原作者与所有贡献者，项目继续以 AGPL-3.0 开源。

## 开源说明

本项目采用 **AGPL-3.0** 开源；**商业使用**（含 SaaS、商业产品集成等）须另行取得授权。源代码可自本仓库获取，使用 `build.sh` 可本地编译各平台二进制。欢迎通过 Issue / Pull Request 参与。

## 目录

- [功能特性](#功能特性)
- [系统要求](#系统要求)
- [安装](#安装)
- [快速开始](#快速开始)
- [文档与变更](#文档与变更)
- [参与开发](#参与开发)
- [免责声明](#免责声明)
- [许可证](#许可证)

## 功能特性

- 用户信息与网盘目录列表、文件详情、上传/下载、创建目录、移动/复制/重命名/删除
- 分享创建与取消、分享列表、转存他人分享
- JSON 输出、管道模式（与 `jq` 等组合）；可选 **OpenClaw** 技能（见 [openclaw/kuake_skill/](openclaw/kuake_skill/)）：普通用户只需安装 [Releases](https://github.com/M-Ydc/kuake_cli/releases) 中的 `kuake`、配置 `PATH` 与 `KUAKE_COOKIE`（说明见 [openclaw/kuake_skill/SKILL.md](openclaw/kuake_skill/SKILL.md) 与 [docs/cli.md](docs/cli.md)）
- **`kuake-mcp` MCP server**：以 stdio 方式将 14 个网盘操作暴露为 MCP 工具，配合 Claude Code 等 MCP 客户端使用；通过 `KUAKE_DENY_OPS` / `KUAKE_DENY_PATHS` / `KUAKE_DENY_EXTS` / `KUAKE_MAX_UPLOAD_MB` / `KUAKE_DOWNLOAD_DIR` 等环境变量控制可执行的操作与沙箱（见 [.mcp.json.example](.mcp.json.example)）
- **大文件下载引擎**（本 fork 重点改进）：
  - 直链以**桌面客户端身份**申请，真正走会员通道；`__puus` 会话票据自动保活（超过 100 分钟主动续期，取流遇 403 自动换票并重新签发直链）
  - 体积 ≥16 MiB 的文件默认拆成 **16 条 HTTP Range 连接**并发取流，绕开夸克的单连接限速墙：实测同一文件单连接 0.10 MiB/s，16 连接 16.51 MiB/s。`--parts 1..64` 或 `KUAKE_DOWNLOAD_PARALLEL` 调整连接数，`KUAKE_DOWNLOAD_PART_MB` 调整分片大小（默认 8 MiB）
  - 数据**就地写入最终目标路径**，不再有"缓存副本 + 完成时复制"这一步，磁盘峰值只有 1 倍文件大小；目录内多文件可用 `--workers 1..16` 并发
  - **断点续传**：进度位图存放于用户缓存，重跑同一命令只补写缺失分片；已证明下载完整的文件幂等跳过，不重下也不产生备份
  - **同名文件绝不覆盖**：无法归属到一次已完成下载时，改名为 `原名.kuake-backup-时间戳` 保留后重新下载（备份重名追加 `-1`、`-2`）
  - 完成前校验字节数：传输被截断会报错并保留现场供续传，不会交付残缺文件；HTTP/2 连接轮换（服务端 GOAWAY）自动重试，不会中断长任务

凭证优先从 `KUAKE_COOKIE` / `KUAKE_PUS+KUAKE_PUUS` / `-cookies` 读取。`config.json` 与 `-c, --config` 已不再支持，旧凭据请改用环境变量或 `.env`。

本仓库的发布版（v1.0 起）均包含 `kuake auth save` / `auth status` / `auth clear` 凭证持久化命令。若你仍在使用上游 **v1.5.0 正式发布版**，该版本不含这些命令，请改用环境变量或 `.env`。

更多用法见 [docs/cli.md](docs/cli.md)。环境变量模板见 [.env.example](.env.example)；存在 `.env` 时 `kuake` 会从当前工作目录加载（可用 `KUAKE_LOAD_DOTENV=0` 关闭），不覆盖已 export 的变量。

更多文档见：

- [specs/architecture/spec.md](specs/architecture/spec.md)
- [openclaw/kuake_skill/SKILL.md](openclaw/kuake_skill/SKILL.md)（OpenClaw 技能说明）

## 系统要求

- Linux / macOS / Windows
- 有效的夸克网盘账号与 Cookie

## 安装

### 从源码构建

需要 **Go 1.25+**（与 `go.mod` 一致）与 Git。

```bash
git clone https://github.com/M-Ydc/kuake_cli.git
cd kuake_cli
chmod +x build.sh
./build.sh
```

构建产物位于 `dist/`：CLI 为 `kuake-{version}-{os}-{arch}`；MCP server 为 `kuake-mcp-{os}-{arch}`（5 平台）。

### 预编译二进制

从本仓库 [Releases](https://github.com/M-Ydc/kuake_cli/releases) 下载对应平台文件，文件名与版本以 Release 页为准。

## 快速开始

以下方式适用于本仓库的所有版本：

1. 复制 [.env.example](.env.example) 为 `.env`，取消 `KUAKE_COOKIE` 行的注释并填入浏览器复制的完整 Cookie。将 `.env` 放在运行命令的当前目录；也可直接设置环境变量 `KUAKE_COOKIE`。**勿提交或分享含真实 Cookie 的文件。**
2. 在项目目录执行（二进制名以你本机为准）：

```bash
./kuake user
./kuake list "/"
./kuake upload "file.txt" "/file.txt"
```

**凭证持久化**：设置 Cookie 后可执行 `./kuake auth save` 保存凭证，使用 `./kuake auth status` 查看配置状态、`./kuake auth clear` 清除持久化 Cookie。Linux/macOS 上凭证文件权限为 `0600`，Windows 上使用仅允许当前用户访问的受保护 ACL；命令不会输出 Cookie 值。详情见 [CLI 文档](docs/cli.md#cookie-持久化v160-及以上版本)。

### 下载大文件

```bash
# 单个文件：体积 ≥16 MiB 时自动启用 16 条 Range 连接
./kuake download "/movie.mkv" ./downloads

# 手动指定连接数（1–64；1 = 关闭分片，走单连接）
./kuake download "/movie.mkv" ./downloads --parts 32

# 目录递归下载，同时下 4 个文件
./kuake download "/folder" ./downloads --workers 4

# 递归下载根目录且未指定目标时，默认写入 ./quark-download
./kuake download "/"

# 管道：先列目录再批量下载
./kuake list "/videos" --stream | ./kuake download "./downloads"
```

命令行 `--parts` 优先于环境变量：

```bash
export KUAKE_DOWNLOAD_PARALLEL=24   # 分片连接数，默认 16
export KUAKE_DOWNLOAD_PART_MB=16    # 分片大小（MiB，1–512），默认 8；调小可让续传粒度更细
export KUake_DEBUG=1                # 打印脱敏调试信息（直链身份、分片模式）；Linux 下该变量名大小写敏感
```

> **连接数不是越多越快**：同一 SVIP 账号实测 16 连接 16.51 MiB/s，32 连接反而降到 8.45 MiB/s——默认值 16 就是按这组数据定的。

中断后**重跑同一条命令即可续传**：只补写缺失的分片，已证明完整的文件直接跳过。目标位置若已有同名文件且无法归属到一次已完成的下载，会被改名为 `原名.kuake-backup-时间戳` 保留，不会被覆盖。

更多参数与凭证回退方式见 [docs/cli.md](docs/cli.md)；从源码运行见下方「参与开发」。

## 文档与变更


| 文档                                             | 说明                                                                 |
| ---------------------------------------------- | ------------------------------------------------------------------ |
| [docs/cli.md](docs/cli.md)                     | CLI 配置、命令表、JSON 约定与示例                                              |
| [docs/CHANGELOG.md](docs/CHANGELOG.md)         | 版本变更记录                                                             |
| [docs/DISCLAIMER.md](docs/DISCLAIMER.md)       | 完整免责声明                                                             |
| [openclaw/kuake_skill/](openclaw/kuake_skill/) | 给 **OpenClaw 普通用户**：把内含 `SKILL.md` 的文件夹配进 OpenClaw 的技能目录；另从 [Releases](https://github.com/M-Ydc/kuake_cli/releases) 安装 `kuake` 并加入 `PATH`，按 [docs/cli.md](docs/cli.md) 配置 `KUAKE_COOKIE` 等即可，无需本仓库其它文件 |
| [.mcp.json.example](.mcp.json.example)         | `kuake-mcp` MCP server 的 Claude Code 集成模板：列出 `KUAKE_COOKIE` 与黑名单/沙箱环境变量；复制为 `.mcp.json` 并填入实际 cookie 即可（已加入 `.gitignore`，不会被提交） |


## 参与开发

**提交 PR 前**（与 [.github/workflows/ci.yml](.github/workflows/ci.yml) 中 **lint** / **test** 一致）：

```bash
golangci-lint run ./...
go test ./... -count=1
```

`golangci-lint` 规则见 [.golangci.yml](.golangci.yml)；未安装时可用 `go install github.com/golangci/golangci-lint/cmd/golangci-lint@v1.63.4`，并将 `$(go env GOPATH)/bin` 加入 `PATH`。

**作为其它项目的 Go 模块依赖**：

```bash
go get github.com/zhangjingwei/kuake_cli@latest
```

> module 路径沿用上游 `go.mod` 声明，本 fork 未改名。若要引入本仓库的代码，请在自己的 `go.mod` 里加 `replace`：
>
> ```
> replace github.com/zhangjingwei/kuake_cli => github.com/M-Ydc/kuake_cli v1.0.0
> ```

## 免责声明

本工具为**非官方**第三方项目，与夸克网盘官方无关；使用可能导致账号风险、数据丢失或 API 变更导致不可用等，**风险自负**。使用即表示您已阅读并同意完整条款，详见 [docs/DISCLAIMER.md](docs/DISCLAIMER.md)。

## 许可证

本项目采用 **AGPL-3.0**，详见 [LICENSE](LICENSE)。衍生作品须以相同协议开源。**商业使用**请联系维护者取得授权。

上游原创作与版权归 [zhangjingwei](https://github.com/zhangjingwei/kuake_cli) 所有。

欢迎提交 Issue 与 Pull Request。

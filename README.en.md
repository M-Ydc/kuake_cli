# Kuake CLI

[中文说明](README.md) · [License](LICENSE)

A command-line tool for managing files on **Quark Cloud Drive** (夸克网盘).

> This repository is an **independent fork** of [zhangjingwei/kuake_cli](https://github.com/zhangjingwei/kuake_cli). Versioning restarts at **v1.0**; prebuilt artifacts are published to this repository's [Releases](https://github.com/M-Ydc/kuake_cli/releases). Thanks to the original author and all contributors — the project remains AGPL-3.0 licensed.

## Open source notice

This project is licensed under **AGPL-3.0**. **Commercial use** (including SaaS and integration into commercial products) requires a separate license. Source code is available from this repository; run `./build.sh` to build binaries for multiple platforms locally. Issues and pull requests are welcome.

## Table of contents

- [Features](#features)
- [Requirements](#requirements)
- [Installation](#installation)
- [Quick start](#quick-start)
- [Documentation](#documentation)
- [Development](#development)
- [Disclaimer](#disclaimer)
- [License](#license)

## Features

- User profile, directory listing, file metadata, upload/download, create folder, move/copy/rename/delete
- Create and revoke shares, list shares, save others’ shares to your drive
- JSON output and pipe-friendly mode (e.g. with `jq`); optional **OpenClaw** skill ([openclaw/kuake_skill/](openclaw/kuake_skill/)): install `kuake` from [Releases](https://github.com/M-Ydc/kuake_cli/releases), add it to `PATH`, set `KUAKE_COOKIE` (see [openclaw/kuake_skill/SKILL.md](openclaw/kuake_skill/SKILL.md) and [docs/cli.md](docs/cli.md))
- **`kuake-mcp` MCP server**: a stdio MCP server exposing the 14 drive operations as MCP tools for clients like Claude Code. An env-driven blacklist (`KUAKE_DENY_OPS` / `KUAKE_DENY_PATHS` / `KUAKE_DENY_EXTS` / `KUAKE_MAX_UPLOAD_MB` / `KUAKE_DOWNLOAD_DIR`) restricts which operations and paths the MCP client can reach (see [.mcp.json.example](.mcp.json.example))
- **Large-file download engine** (this fork's main improvement):
  - Download links are requested with the **desktop client identity**, so the member speed channel is actually used. The `__puus` session ticket is kept alive automatically (refreshed after 100 minutes; a 403 mid-transfer re-authenticates and re-signs the link)
  - Files of 16 MiB and up are fetched over **16 parallel HTTP Range connections** by default, getting around Quark's per-connection bandwidth wall — measured on one file: 0.10 MiB/s single-connection vs 16.51 MiB/s at 16 connections. Tune with `--parts 1..64` or `KUAKE_DOWNLOAD_PARALLEL`, and shard size with `KUAKE_DOWNLOAD_PART_MB` (default 8 MiB)
  - Bytes are written **in place at the final destination**, so peak disk usage is 1× the file size; several files in a directory can run concurrently with `--workers 1..16`
  - **Resume**: the part bitmap lives in the user cache, so re-running the same command only fills in the missing parts, and a file already proven complete is skipped — no re-download, no backup copy
  - **An existing file is never overwritten**: when it cannot be attributed to a finished download it is renamed to `name.kuake-backup-<timestamp>` (`-1`, `-2` on collision) and kept
  - The byte count is verified before a file is considered done: a truncated transfer fails and preserves state for resume instead of delivering a partial file, and HTTP/2 connection rotation (server `GOAWAY`) is retried automatically so long jobs survive

Credentials are read from `KUAKE_COOKIE`, `KUAKE_PUS+KUAKE_PUUS`, or `-cookies`. `config.json` and the `-c, --config` flag are no longer supported — move old credentials to an environment variable or a `.env` file.

Every release from this repository (v1.0 onwards) includes the `kuake auth save` / `auth status` / `auth clear` persistence commands. The upstream **v1.5.0 release** does not; use environment variables or `.env` with that release.

For full CLI usage see [docs/cli.md](docs/cli.md). Copy [.env.example](.env.example) as a template for environment variables. If a `.env` file exists, `kuake` loads it from the current working directory after parsing flags (set `KUAKE_LOAD_DOTENV=0` to disable). Values already exported in the shell are not overwritten.

More documentation:

- [specs/architecture/spec.md](specs/architecture/spec.md)
- [openclaw/kuake_skill/SKILL.md](openclaw/kuake_skill/SKILL.md) (OpenClaw skill)

## Requirements

- Linux, macOS, or Windows
- A valid Quark Cloud Drive account and browser Cookie

## Installation

### Build from source

Requires **Go 1.25+** (as in `go.mod`) and Git.

```bash
git clone https://github.com/M-Ydc/kuake_cli.git
cd kuake_cli
chmod +x build.sh
./build.sh
```

Artifacts are written under `dist/`: CLI as `kuake-{version}-{os}-{arch}` and MCP server as `kuake-mcp-{os}-{arch}` (5 platforms).

### Prebuilt binaries

Download the archive for your OS from this repository's [Releases](https://github.com/M-Ydc/kuake_cli/releases). Exact filenames follow the release page for each version.

## Quick start

These steps work with every version of this repository:

1. Copy [.env.example](.env.example) to `.env`, uncomment `KUAKE_COOKIE`, and fill in the complete Cookie copied from your browser. Keep `.env` in the directory where you run the command, or set the `KUAKE_COOKIE` environment variable directly. **Do not commit or share files containing your Cookie.**
2. In the project directory (adjust the binary name for your build):

```bash
./kuake user
./kuake list "/"
./kuake upload "file.txt" "/file.txt"
```

**Credential persistence:** After setting the Cookie, run `./kuake auth save` to persist it, `./kuake auth status` to inspect its status, or `./kuake auth clear` to remove it. The stored file uses mode `0600` on Linux/macOS and a protected, current-user-only ACL on Windows; these commands do not print Cookie values. See the [CLI documentation](docs/cli.md#cookie-持久化v160-及以上版本).

### Downloading large files

```bash
# Single file: 16 Range connections kick in automatically at 16 MiB and up
./kuake download "/movie.mkv" ./downloads

# Set the connection count explicitly (1-64; 1 disables sharding)
./kuake download "/movie.mkv" ./downloads --parts 32

# Recursive directory download, 4 files at a time
./kuake download "/folder" ./downloads --workers 4

# Downloading "/" with no destination writes into ./quark-download
./kuake download "/"

# Pipe mode: list a directory, then download it
./kuake list "/videos" --stream | ./kuake download "./downloads"
```

The `--parts` flag wins over the environment:

```bash
export KUAKE_DOWNLOAD_PARALLEL=24   # range connections, default 16
export KUAKE_DOWNLOAD_PART_MB=16    # shard size in MiB (1-512), default 8; smaller = finer resume granularity
export KUake_DEBUG=1                # redacted debug output: link identity, shard mode (case-sensitive on Linux)
```

> **More connections are not faster**: on the same SVIP account, 16 connections measured 16.51 MiB/s while 32 dropped to 8.45 MiB/s — the default of 16 comes from those numbers.

After an interruption, **just re-run the same command**: only the missing parts are fetched, and a file already proven complete is skipped. A pre-existing file of the same name is never overwritten — it is kept as `name.kuake-backup-<timestamp>`.

See [docs/cli.md](docs/cli.md) for flags and credential fallbacks. For running from source during development, see **Development** below.

## Documentation

| Document | Description |
| -------- | ----------- |
| [docs/cli.md](docs/cli.md) | CLI configuration, commands, JSON conventions, examples |
| [docs/CHANGELOG.md](docs/CHANGELOG.md) | Release history |
| [docs/DISCLAIMER.md](docs/DISCLAIMER.md) | Full disclaimer |
| [openclaw/kuake_skill/](openclaw/kuake_skill/) | **OpenClaw users:** add the folder that contains `SKILL.md` to your OpenClaw skill paths; install `kuake` from [Releases](https://github.com/M-Ydc/kuake_cli/releases) and `PATH`, configure `KUAKE_COOKIE` per [docs/cli.md](docs/cli.md). No other files from this repo are required. |
| [.mcp.json.example](.mcp.json.example) | Claude Code MCP integration template for `kuake-mcp`: shows `KUAKE_COOKIE` plus blacklist/sandbox env vars. Copy to `.mcp.json` with your real cookie (already in `.gitignore`). |

## Development

**Before opening a PR**, run the same checks as in [.github/workflows/ci.yml](.github/workflows/ci.yml) (**lint** / **test**):

```bash
golangci-lint run ./...
go test ./... -count=1
```

Lint rules live in [.golangci.yml](.golangci.yml). Install the linter with e.g. `go install github.com/golangci/golangci-lint/cmd/golangci-lint@v1.63.4` and add `$(go env GOPATH)/bin` to `PATH`.

**As a Go module dependency** in another project:

```bash
go get github.com/zhangjingwei/kuake_cli@latest
```

> The module path still follows the upstream `go.mod`; this fork did not rename it. To depend on this repository instead, add a `replace` directive in your own `go.mod`:
>
> ```
> replace github.com/zhangjingwei/kuake_cli => github.com/M-Ydc/kuake_cli v1.0.0
> ```

## Disclaimer

This tool is an **unofficial** third-party project and is not affiliated with Quark Cloud Drive. Use may involve account risk, data loss, or breakage when APIs change—**use at your own risk**. By using the software you acknowledge the full terms in [docs/DISCLAIMER.md](docs/DISCLAIMER.md).

## License

This project is under **AGPL-3.0**; see [LICENSE](LICENSE). Derivative works must use the same license. **Commercial use** requires permission from the maintainers.

The original work and its copyright belong to [zhangjingwei](https://github.com/zhangjingwei/kuake_cli).

Issues and pull requests are welcome.

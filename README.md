<p align="center">
  <img src="assets/logo.png" width="96" height="96" alt="OpenCode Zen Free OAuth logo">
</p>

<h1 align="center">OpenCode Zen Free OAuth</h1>

<p align="center">
  <a href="https://github.com/WizisCool/oh-my-cpa">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/WizisCool/oh-my-cpa/main/apps/web/src/shared/assets/brand/omc-wordmark-dark.svg">
      <img src="https://raw.githubusercontent.com/WizisCool/oh-my-cpa/main/apps/web/src/shared/assets/brand/omc-wordmark-light.svg" alt="Oh-My-CPA" height="22">
    </picture>
  </a>
</p>

<p align="center">
  OpenCode Zen's free models adapted for Oh-My-CPA, compatible with
  <a href="https://github.com/router-for-me/CLIProxyAPI">CLIProxyAPI</a>
</p>

<p align="center">
  <a href="https://github.com/Atamg1994/omc-opencode-zen-free-oauth/releases"><img src="https://img.shields.io/github/v/release/Atamg1994/omc-opencode-zen-free-oauth?label=release" alt="Release"></a>
  <a href="https://github.com/Atamg1994/omc-opencode-zen-free-oauth/actions/workflows/build.yml"><img src="https://github.com/Atamg1994/omc-opencode-zen-free-oauth/actions/workflows/build.yml/badge.svg" alt="CI"></a>
  <img src="https://img.shields.io/badge/CLIProxyAPI-v8+-4f46e5" alt="CLIProxyAPI v8+">
  <img src="https://img.shields.io/badge/license-MIT-blue" alt="MIT license">
</p>

<p align="center">
  <a href="README.md">English</a> · <a href="README.zh-CN.md">简体中文</a>
</p>

OpenCode Zen Free OAuth adds the `opencode-zen-free-oauth` provider to
CLIProxyAPI. It signs in with your personal OpenCode account through OpenCode
Desktop's OAuth device flow, discovers the free models Zen lists today, and
sends each request exactly as OpenCode Desktop 2.6.7 does: desktop headers,
gzip bodies and agent tool-name aliasing, with no separate process.

The plugin is developed and maintained as part of the
[Oh-My-CPA](https://github.com/WizisCool/oh-my-cpa) ecosystem, the self-hosted
control plane and usage console for CLIProxyAPI.

> **Separate plugin (`v0.2.0`)**: this fork is published under its own id
> `omc-opencode-zen-free-oauth` and provider key `opencode-zen-free-oauth`, so it
> can coexist with the original `omc-opencode-zen-free` plugin. Existing
> personal auth files of the previous plugin migrate on reload. See
> [CHANGELOG.md](CHANGELOG.md) for the full list of changes.

## Personal OpenCode OAuth, no shared key

This plugin signs in through OpenCode Desktop's own OAuth device flow
(`client_id: opencode-desktop`). It stores your personal `access`/`refresh`
token (CPA auth file, or OpenCode's `auth.json` / `opencode.db`, or explicit
`auth_file`), refreshes it automatically before expiry, and sends it as Bearer.
Each personal OpenCode account is its own credential, so several accounts can
coexist. A credential is named after the account email
(`opencode-zen-oauth-<email>.json`), the same way the neighbouring plugins name
theirs, with the token hash kept only as a fallback when the email cannot be
read.

On a phone the panel that started the sign-in is usually navigated to
opencode.ai (or frozen in the background) while the code is approved in a
browser. The plugin therefore finishes the device flow in the background and
writes the finished credential into CPA's auth directory itself; CPA picks the
file up and the account appears even if the dialog never polled again. The
sign-in window follows the device code lifetime (`expires_in`, 10 minutes) plus
a short grace instead of stopping at 5 minutes.

Existing auth files from the previous provider key (`"type":
"opencode-zen-free"`) are still accepted and are rewritten to
`opencode-zen-free-oauth` on reload, so a personal token keeps working without a
new sign-in. The legacy shared `public` value is never sent.

Personal Zen keys still belong to CPA's built-in OpenCode Zen provider (or
OpenCode's own `opencode` provider), which takes several keys. This plugin is
only the free tier with a personal OpenCode OAuth token.

## What Zen requires, and what the plugin does

Zen's free tier answers a request only when it is OpenCode's own. The plugin
sends exactly what OpenCode Desktop 2.6.7 sends, header for header and in its
order:

- OpenCode's desktop `User-Agent` (`opencode/latest/<version>/desktop`, default
  `2.6.7`) and `x-opencode-client: desktop`.
- Its session id under `x-opencode-session`, in OpenCode's own `ses_…` shape.
- `Accept: */*`, `Content-Type: application/json` and a gzip-compressed body
  with `Content-Encoding: gzip`.
- The `<env>` block every OpenCode prompt ends with, naming the working directory
  the agent's prompt states (or this host's home folder when it names none). A
  literal placeholder there is refused, so the block always names a path.
- The seven core OpenCode tools (`bash`, `edit`, `glob`, `grep`, `read`, `shell`,
  `write`) when the agent did not declare them, described as not available; every
  other agent tool is sent under a neutral `tool_N` alias and restored on the
  way back, in streaming and non-streaming responses alike.

A model Zen no longer gives free is answered as an unknown model naming the free
ones, not as a credential failure, so CPA can route the request elsewhere.

## Features

- Personal OpenCode OAuth device-flow sign-in with automatic token refresh.
- Free-model discovery from Zen's live list, which carries each model's limits,
  modalities, reasoning levels and the protocol it is asked at. The list is read
  at most once a minute and persisted across restarts; models.dev's v2 catalog and the
  shipped protocol table stand in only when an older list carries ids alone.
  A model Zen lists as `-free` that neither source describes yet is offered too,
  on Chat Completions.
- OpenAI Chat Completions in and out, streaming and non-streaming. Zen always
  streams; a non-streaming client is answered from the stream read out.
- Tool calls preserved. Zen's models often call OpenCode's own tool names; a call
  is given the agent's tool whose name differs only in case (`bash` to `Bash`), or
  else only in case and `_`/`-` (`todowrite` to `todo_write`), when exactly one
  does. A call of a tool the agent does not have reaches the agent as the model
  called it, like any other provider's.
- Refused tool names renamed. Zen refuses some names outright with a 429 (a name
  with `terminal` in it, `ReportFindings` beside `ScheduleWakeup`, DSH's
  `subagent_fork` and `read_image` beside `working_directory`, ZCode's workflow
  pairs, and a name with `run_code` in it). Those go to Zen under other names, in
  the agent's past calls and `tool_choice` too, and a call of one comes back under
  the agent's own name.
- A stream Zen closes before its `[DONE]` ends as an ordinary stop that says it
  was cut short, when the reply said something and no tool call is unfinished.
- Per-credential concurrency control.
- Import of an existing `"type": "opencode-zen-free-oauth"` auth file, and
  migration of legacy `"type": "opencode-zen-free"` auth files.
- Error mapping that keeps the shared-allowance 429 and an identity 403 on their
  own status codes instead of folding them into a generic upstream failure. A limit
  also states how long it still runs — the upstream's `Retry-After` when it sends
  one, otherwise the free tier's 00:00 UTC reset — so CPA rests the model instead
  of retrying against a spent allowance.

## Installation

Add this repository as a plugin-store source:

```yaml
plugins:
  enabled: true
  dir: /path/to/plugins
  store-sources:
    - https://raw.githubusercontent.com/Atamg1994/omc-opencode-zen-free-oauth/main/registry.json
  configs:
    omc-opencode-zen-free-oauth:
      enabled: true
```

Then install `omc-opencode-zen-free-oauth` from the plugin store and open its sign-in
tile in your panel. The store and shared-library name is `omc-opencode-zen-free-oauth`;
the CPA credential provider identifier is `opencode-zen-free-oauth`. See
[docs/USAGE.md](docs/USAGE.md) for sign-in, configuration, model and error
details.

Releases are created by GitHub Actions whenever a `v*` tag is pushed.

## Configuration

| Field | Type | Default | Values |
| --- | --- | --- | --- |
| `max_concurrency` | integer | `2` | 1–100 requests per credential |
| `opencode_version` | string | `2.6.7` | OpenCode Desktop release the client claims when its updater cannot be read |
| `exclude_models` | array | `[]` | Model ids this plugin never advertises |

Zen's free tier refuses the exact `User-Agent` older OpenCode releases sent, so
`opencode_version` is a floor: the plugin asks OpenCode's updater at most every
six hours and uses a newer release it names. A stale mirror that answers an older
version is never taken.

`exclude_models` matters when this credential has the highest priority and no
other provider serves a model: naming an id here keeps CPA from routing it to the
free tier at all.

### Proxy

Every request made for a credential (chat, model discovery, token refresh)
follows CPA's own order: the `proxy_url` of the credential's auth file, then CPA's
global proxy, then a direct connection. `http`, `https`, `socks5` and `socks5h`
proxies are supported, and `direct` bypasses the global proxy. A proxy that is
invalid or refuses the connection fails the request; the plugin never falls back
to a direct connection. Device sign-in has no credential yet, so it uses the
global proxy.

## Models and routing

The plugin discovers Zen's current free models on start and at most once a minute.
A request for a model the last list did not have asks the list again, at most once
a minute, so a model Zen made free since is served at once. The last good list is
persisted beside the auth material, so a restart keeps it even if Zen cannot be
reached; the shipped bootstrap list is only a first-run answer.

- Model ids are lowercased for CPA routing; Zen's own key goes upstream.
- Retired models and SystemOne models are excluded.
- Only Chat Completions models are advertised. A model Zen serves on Responses or
  Anthropic Messages is left out: this executor speaks chat completions, and
  listing a model it cannot serve is the worse answer.
- A failed list keeps the last good list (the persisted one after a restart);
  with no list at all, the shipped bootstrap list is used.
- A `vendor/model` prefix is trimmed before lookup.
- `deepseek-v4.1-flash-free` is advertised with a 258,624-token context floor: the
  live catalog says 200,000, but an upstream usage of 258,624 tokens was served.
  Reporting more than the vendor accepts routes requests that then fail.

## Requests

Requests go to `https://opencode.ai/inference/openai/v1/chat/completions`, the
base OpenCode 2 sends a chat model to. A streamed reply is forwarded as bare JSON
payloads: the host's OpenAI handler owns the SSE framing and the terminal
`[DONE]`, so a payload reaches the client exactly once.

Zen's models are asked with the agent's tools, the five core stand-ins, and
OpenCode's environment block. A tool call is held until its arguments are whole,
then sent once under the agent's own name. A call with no name is left out, and
the reply's text says so; a turn whose every call was left out ends as an
ordinary answer.

## Development

The plugin implementation lives in [`go/`](go/). Tests run without network access
after modules are downloaded:

```sh
cd go
go mod download
GOPROXY=off GOSUMDB=off go test ./...
GOPROXY=off GOSUMDB=off go vet ./...
```

A local native build for the current machine:

```sh
cd go
CGO_ENABLED=1 go build -buildmode=c-shared -o ../build/omc-opencode-zen-free-oauth.so .
```

Use `.dylib` on macOS and `.dll` on Windows. `build/` is ignored by git.

The release workflow builds these artifacts from a tag:

```text
omc-opencode-zen-free-oauth_<version>_linux_amd64.zip
omc-opencode-zen-free-oauth_<version>_linux_arm64.zip
omc-opencode-zen-free-oauth_<version>_darwin_amd64.zip
omc-opencode-zen-free-oauth_<version>_darwin_arm64.zip
omc-opencode-zen-free-oauth_<version>_windows_amd64.zip
omc-opencode-zen-free-oauth_<version>_windows_arm64.zip
checksums.txt
omc-opencode-zen-free-oauth.omc.json
```

Each archive contains the correctly named `omc-opencode-zen-free-oauth.so`,
`omc-opencode-zen-free-oauth.dylib` or `omc-opencode-zen-free-oauth.dll` at its root.
`checksums.txt` covers every archive, and the plugin store verifies the archive it
downloads against it. `omc-opencode-zen-free-oauth.omc.json` is the optional description
declaration described in [docs/USAGE.md](docs/USAGE.md); the bytes it publishes
are the same bytes the plugin embeds and serves.

See [CONTRIBUTING.md](CONTRIBUTING.md) for commit conventions, test expectations,
and ecosystem development standards.

## Project layout

```text
assets/logo.png          Plugin sticker: the plugin's face in a store
assets/zen.png           OpenCode Zen mark for the sign-in entry
go/                      Go/cgo plugin implementation and tests
go/assets/               Embedded artwork and the omc.json declaration
docs/USAGE.md            Operator installation and usage guide
```

The Go implementation is independent. Protocol provenance, including the
sign-in identity, the request headers and the tool rules, is recorded in
[NOTICE.md](NOTICE.md).

## License

[MIT](LICENSE)

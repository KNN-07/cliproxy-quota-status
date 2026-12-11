# cliproxy-quota-status

A read-only quota dashboard plugin for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI).

It shows, per provider, how much quota your credentials have left, how many are routable right now, when cooling credentials come back, and whether the pool is projected to run dry before the next reset. The page has two views, **Compact** and **Detailed**, and remembers your choice in the browser.

- **No management key.** The page is a plugin resource served at `/v0/resource/plugins/quota-status/view`, which CLIProxyAPI serves without the management key.
- **Read-only.** The plugin never changes CLIProxyAPI. It doesn't reset cooldowns, edit credentials or save files.
- **Cached.** A background poller fetches quota every few minutes. Opening the page only reads the cache, so it never calls the providers.

## Providers

| Provider | What is shown |
| --- | --- |
| Codex | 5h and weekly windows (ChatGPT usage endpoint) |
| Claude | 5h and 7-day windows (Anthropic OAuth usage endpoint) |
| Antigravity | Per model group remaining quota |
| Kimi | Usage windows |
| Everything else | Routing status only (routing, cooling, disabled) |

Quota and profile requests use the same endpoints and headers as the official CLIProxyAPI management UI. Set the top-level `proxy_url` key in the OAuth credential JSON to use the same HTTP, HTTPS, or SOCKS5 proxy for quota polling and CLIProxyAPI inference. The plugin also accepts `proxy-url` as a polling-only alias. Set the override to `direct` or `none` to connect directly. Invalid or unreachable credential proxies cause the poll to fail. Credentials without a proxy override use CLIProxyAPI's HTTP client and its global proxy settings.

## Install

1. Download the build for your platform from [Releases](https://github.com/KNN-07/cliproxy-quota-status/releases) and rename it to `quota-status.so` (Linux), `quota-status.dylib` (macOS) or `quota-status.dll` (Windows). The file name must be `quota-status`; it is the plugin ID.
2. Put it in your CLIProxyAPI plugin directory.
3. Enable it in `config.yaml`:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    quota-status:
      enabled: true
      poll-interval: 5m       # how often to fetch quota (minimum 1m)
      poll-concurrency: 8     # credentials fetched at the same time
      show-labels: false      # false shows "codex #3" instead of account names
      providers: []           # limit to e.g. [codex, claude]; empty = all
```

4. Restart CLIProxyAPI and open:

```
http://<your-proxy>:<port>/v0/resource/plugins/quota-status/view
```

The JSON behind the page is at `/v0/resource/plugins/quota-status/api/quota`.

## Privacy

The page has no login. Anyone who can reach your proxy's address can open it. Tokens, emails and file paths are never included, and account labels are hidden unless you set `show-labels: true`. If your proxy is reachable from the internet, keep `show-labels` off or put the path behind your reverse proxy's auth.

Plugin resource routes are switched off when CLIProxyAPI runs in Home mode.

## Build from source

Requires Go and a C compiler (cgo).

```bash
go test ./...
go build -buildmode=c-shared -o dist/quota-status.so .      # Linux
go build -buildmode=c-shared -o dist/quota-status.dylib .   # macOS
go build -buildmode=c-shared -o dist/quota-status.dll .     # Windows (MinGW)
```

Pushing a `v*` tag builds all platforms and attaches them to a GitHub Release.

## License

MIT

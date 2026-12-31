```
go run cmd/nemo/main.go --config "$(cat ~/.nemo/config.json)" --task "read table.png and transform it into markdown" --output table.md
```

`--output` (only valid with `--task`) writes only the final assistant answer to a file, without reasoning, tool calls, or intermediate text emitted alongside tool calls; the full streamed trace still prints to stdout.

## Config

`--config` takes a path to a JSON file or the JSON text itself. The typed
fields are `base_url`, `model`, `api_key`, `temperature`, `max_tokens`,
`context_window`, `compaction`, `system_prompt` and `headers`; everything else
the endpoint accepts goes into `extra`, whose keys are merged verbatim into the
top level of the request body:

```json
{
  "base_url": "https://openrouter.ai/api/v1",
  "model": "google/gemini-4-neon",
  "api_key": "...",
  "context_window": 1000000,
  "compaction": {
    "enabled": true,
    "reserve_tokens": 16384,
    "keep_recent_tokens": 20000,
    "summary_max_tokens": 0,
    "model": ""
  },
  "extra": {
    "reasoning": { "effort": "xhigh" },
    "provider": { "order": ["Google"] }
  }
}
```

### Context compaction

Context compaction is enabled by default. When `context_window` is unset it
assumes `1000000` tokens (and always listens for provider context-overflow
errors so models with smaller windows still compact and retry automatically).
Older turns are summarized into a structured handoff while keeping recent
messages (`keep_recent_tokens`, default `20000`) verbatim and preserving
tracked `<read-files>` / `<modified-files>`. Set `"compaction": {"enabled": false}`
to disable compaction, `"summary_max_tokens"` to cap the summary reply (`0`
omits `max_tokens`, matching `max_tokens`), or `"model"` to run summarization
on a different model.

Send `/compact` (or `/compact <focus instructions>`) from any prompt surface
(TUI, plain REPL, remote web UI, or WASM) to compact the session manually.

`extra` is provider-specific and passed through unread — the same config
key means nothing to a different endpoint, which rejects or ignores it on
its own terms. The keys nemo sets itself (`model`, `messages`, `tools`,
`tool_choice`, `temperature`, `max_tokens`, `stream`, `stream_options`)
are refused in `extra` at startup; use the typed field where one exists.

`headers` is an optional map of custom HTTP headers (`Authorization` and
`Content-Type` are refused at startup). Every request sets `Referer:
https://github.com/nenadmarkus/nemo` (overridable via `headers`). When
`headers` is omitted and the endpoint targets `openrouter.ai` (or a
subdomain), nemo also sends `HTTP-Referer: https://github.com/nenadmarkus/nemo`
and `X-OpenRouter-Title: nemo` for OpenRouter app attribution; setting
`headers` in config (even to `{}`) disables these automatic attribution
headers.

Reasoning effort is a share of the output-token limit, and reasoning
tokens are billed against `max_tokens` on most providers. With `max_tokens`
unset (nemo's default) the provider's own ceiling applies; a small
`max_tokens` combined with a high effort can be spent entirely on
reasoning, which ends the turn with `finish_reason: "length"` and no
visible answer. Raise `max_tokens` or lower the effort if that happens.

## Containerization

```
docker build -t nemo .   # or: podman build -t nemo .
```

The container runs with a read-only root filesystem. The writable locations are:

- `/work` — the host workspace, bind-mounted read-write
- `/home/nemo` — a named volume for toolchain state and user-level installs:
  Go modules and `go install` binaries, NuGet packages, `dotnet tool`s,
  globally installed npm packages, pipx packages and venvs
- `/tmp` — a tmpfs for scratch files and built binaries

Because `/home/nemo` is a named volume, installs survive between runs and
`--rm` does not throw them away. Remove the volume to start from a clean
toolchain:

```
docker volume rm nemo-home   # or: podman volume rm nemo-home
```

With Docker:

```
docker run --rm -it \
  --read-only \
  --tmpfs /tmp:rw,exec,nosuid \
  --cap-drop=ALL \
  --security-opt=no-new-privileges:true \
  -v nemo-home:/home/nemo:rw \
  -v "$PWD/work:/work:rw" \
  -v "$HOME/.nemo/config.json:/config.json:ro" \
  nemo
```

With rootless Podman on Linux:

```
podman run --rm -it \
  --userns=keep-id:uid=1000,gid=1000 \
  --read-only \
  --tmpfs /tmp:rw,exec,nosuid \
  --cap-drop=ALL \
  --security-opt=no-new-privileges:true \
  -v nemo-home:/home/nemo:rw \
  -v "$PWD/work:/work:rw" \
  -v "$HOME/.nemo/config.json:/config.json:ro" \
  nemo
```

The image defaults `nemo` to UID/GID `1000:1000` (override at build time with
`--build-arg USER_UID=$(id -u) --build-arg USER_GID=$(id -g)` if needed). Under
rootless Podman, `--userns=keep-id:uid=1000,gid=1000` maps your host user to
`nemo` inside the container so `/work` is writable (with files owned by your
host user), `/config.json` is readable even at mode `0600`, and `/home/nemo`
has matching ownership. If `nemo-home` was created earlier without
`--userns=keep-id`, remove it once with `podman volume rm nemo-home` so it is
recreated with the right ownership. On SELinux-enforcing distributions (such as
Fedora or RHEL), append `,Z` to the `/work` mount and `,z` to the
`/config.json` mount.

`/config.json` is a read-only bind mount of the host config, independent of the
home volume; it is mounted `:ro` and nothing in the container writes to it.

The image ships Go, Node.js (LTS) + `pnpm`, the .NET SDK, Python + `uv`, C/C++
build and binary tools (`cmake`, `ninja`, `gdb`, `strace`, `patchelf`), data
and rendering CLIs (`sqlite3`, `jq`, `yq`, `shellcheck`, `graphviz`,
`imagemagick`, `rsvg-convert`), headless Chromium, and a headless X11/D-Bus
stack (`xvfb`, `openbox`, `xdotool`, `wmctrl`, `scrot`, Mesa software GL).
`tini` runs as PID 1 so spawned subprocesses are reaped cleanly. The toolchain
state directories already point into the home volume (`GOPATH`, `GOCACHE`,
`NUGET_PACKAGES`, `NPM_CONFIG_PREFIX`, `PNPM_HOME`, `PIPX_HOME`, `UV_*`), so
installs work without touching the read-only rootfs; the Chromium bundles are
the exception and live on the image itself. To verify the wiring:

```
docker run --rm --read-only -v nemo-home:/home/nemo --entrypoint sh nemo -c \
  'go env GOPATH; npm config get prefix; dotnet --version; node --version'
```

## Headless browser

Chromium is installed by Playwright into `/opt/ms-playwright`, together with
the `playwright` CLI and Node library. Like the Go toolchain it lives on the
image rather than in the home volume, so it is shared by every container
started from the image and is not lost when the volume is recreated.

From a shell:

```
chromium --dump-dom https://example.com
chromium --screenshot=/work/page.png --window-size=1280,800 https://example.com
chromium --print-to-pdf=/work/page.pdf https://example.com
```

or, with the Playwright CLI:

```
playwright screenshot https://example.com /work/page.png
playwright pdf https://example.com /work/page.pdf
```

`chromium` is a small wrapper around the Playwright bundle that adds
`--headless --no-sandbox --disable-dev-shm-usage --disable-gpu --log-level=3`.
The Chromium sandbox cannot be used in this container (unprivileged user,
`--cap-drop=ALL`, `--security-opt=no-new-privileges`), and `/dev/shm` is only
64 MB, so a bare launch aborts or crashes. The container is the sandbox here;
run it with `--cap-drop=ALL` as above rather than giving the browser privileges
back. There is no D-Bus in the container either, so `--log-level=3` hides the
harmless errors Chromium logs on every run; pass `--log-level=0` to see them
again.

From Node, Playwright launches the browser with those flags on its own:

```js
// node shot.js
const { chromium } = require('playwright'); // NODE_PATH points at /usr/local/lib/node_modules

(async () => {
  const browser = await chromium.launch();
  const page = await browser.newPage();
  await page.goto('https://example.com');
  await page.screenshot({ path: '/work/example.png', fullPage: true });
  console.log(await page.title());
  await browser.close();
})();
```

`NODE_PATH` is only consulted by `require`, so an ES module script has to
import the package from a local `node_modules` (see below) instead.

The Playwright version is pinned in the Dockerfile, because a browser bundle
only runs with the Playwright release that installed it. To get another browser
or another version, install it into the home volume:

```
PLAYWRIGHT_BROWSERS_PATH=$HOME/.cache/ms-playwright playwright install firefox
```

`PLAYWRIGHT_BROWSERS_PATH` is already exported in the image, so the assignment
is what keeps the download out of the read-only `/opt`; export it for later
runs of that browser as well. A project pinned to a different Playwright
version installs its own `playwright` package and its own bundles the same way.

To verify the browser works under the hardened flags:

```
docker run --rm --read-only --tmpfs /tmp:rw,exec,nosuid --cap-drop=ALL \
  --security-opt=no-new-privileges:true -v nemo-home:/home/nemo \
  --entrypoint chromium nemo --dump-dom 'data:text/html,<p>ok</p>'
```

## Remote control

`-serve host:port` starts a headless single-session HTTP/SSE server with an
embedded status page (`/`), SSE event stream (`/events`), JSON commands
(`POST /message`, `POST /cancel`), and file/image/paste attachment uploads
(`POST /attachments`, `DELETE /attachments/{id}`). It cannot be combined with
`-task`, `-output` or `-plain`.

```
nemo -config ~/.nemo/config.json -serve 127.0.0.1:8787
```

To serve HTTPS directly, pass `-tls`. A bare `-tls` (with no following value,
at the end of the command line or immediately followed by another flag)
generates an ephemeral self-signed ECDSA certificate on every startup:

```
nemo -config ~/.nemo/config.json -serve 127.0.0.1:8787 -tls
```

The generated certificate covers `localhost`, `127.0.0.1`, `::1`, the machine
hostname, and the host or IP named in `-serve` (wildcard binds such as
`0.0.0.0` are skipped). It is kept in memory and never written to disk.
Clients must trust it or skip certificate verification; because it is
regenerated on each restart, a browser exception is expected.

`-tls ""` and `-tls=` leave TLS disabled (plain HTTP), matching the previous
behavior for wrapper scripts. Use the `-tls=PATH` form when a path starts with
`-`.

With a non-empty value, `-tls` names PEM files. A single existing file is
treated as a combined certificate+key PEM:

```
nemo -config ~/.nemo/config.json -serve 100.64.0.2:8787 \
  -tls combined.pem
```

For separate files, pass a comma-separated pair:

```
nemo -config ~/.nemo/config.json -serve 100.64.0.2:8787 \
  -tls cert.pem,key.pem
```

If the value is not an existing file, it must contain exactly one comma: the
value is split on that comma (spaces around the paths are ignored), both
resulting files must exist, and a value with no comma or more than one comma
is rejected. The existing-file check takes precedence, so a path containing a
comma still works if that exact file exists. The listener speaks TLS 1.2+ with
HTTP/2 and prints an `https://` URL.

The certificate must be valid for the host/IP the client uses (including any
IP SAN), and the browser must trust its issuer; a self-signed certificate
works only after installing it as trusted on the client.

By default, nemo generates a random 32-byte bearer token (64 lowercase hex
characters), prints it once to stdout after binding, and requires
`Authorization: Bearer <token>` on every API request. The token lives only in
memory and rotates on restart; query-string tokens are rejected.

Pass `-no-auth` (only valid with `-serve`) to disable built-in authentication
when an external boundary (SSH tunnel, authenticating TLS reverse proxy, or
tailnet ACL) enforces access control. Because the agent runs shell commands,
`-no-auth` emits a startup warning — including on loopback, where browser DNS
rebinding can reach `127.0.0.1`.

### Deployment notes

- **TLS & reverse proxies**: without `-tls`, nemo serves plain
  HTTP; either enable native TLS or terminate TLS at a reverse proxy, Tailscale,
  or SSH tunnel. Disable proxy response buffering for
  `/events` (nemo sends `X-Accel-Buffering: no` and 15-second SSE heartbeats),
  set proxy read/idle timeouts above 15 seconds, preserve the original `Host`
  header for cross-origin checks, and do not log the `Authorization` header.
- **Containers**: a loopback listener (`127.0.0.1:8787`) inside a container is
  not reachable via ordinary `-p` port publishing. Either run a sidecar/proxy
  in the same network namespace, or bind an explicit non-loopback address inside
  the container (`-serve 0.0.0.0:8787`) and publish only to host loopback
  (`-p 127.0.0.1:8787:8787`), keeping the default bearer token enabled unless
  the ingress enforces its own auth.
- **Fixed v0 limits**: 60-minute turn deadline; 1 MiB JSON request body cap;
  attachments up to 16 MiB for UTF-8 text and general files (PDF, XLSX, DOCX,
  PPTX, CSV, ZIP, SQLite, Parquet, audio/video, etc.) and 4 MiB for raster
  images (`webp`, `png`, `jpeg`, `gif`, `bmp`) with 32 pending / 64 MiB pending
  total, 16 per turn, and a 30-minute pending TTL from upload; consumed files
  are retained on disk up to 128 MiB with oldest-first pruning and removed on
  shutdown. In the web UI, you can paste large text (> 512 lines or > 64 KiB),
  paste images, drag & drop any file, or use the `+` attach button (images are
  resized to at most 2000px and converted to WebP in the browser before upload,
  falling back to JPEG if the browser lacks WebP canvas encoding; text files
  and pastes are inspected with the `read` tool, while binary/document files
  are saved with their original extension for the agent's tools; note that
  `read` paginates text by line, so multi-line attachments read in chunks while
  a single line over 64 KiB is truncated); bounded view (200 turns / 2 MiB; 1
  MiB / 1024 items per turn); 4 MiB / 2048-event replay and per-client buffers;
  at most 16 concurrent SSE streams.

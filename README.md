<img src="internal/web/static/stroller.svg" width="128px" height="128px">

# Stroller



A personal web app for recording live streams.

Paste a public HTTP or HTTPS stream URL, choose a filename and start recording. Set a timer or stop manually. Download the MP4 when you're done. Stroller saves the original audio and video.

## Environment variables

| Variable | Required | Description |
| --- | --- | --- |
| `RECORDINGS_DIR` | Yes for local development | Directory for MP4 recordings |
| `LOGIN` | Yes | Account username |
| `PASSWORD_HASH` | Yes | Bcrypt password hash |
| `MIN_FREE_GB` | No | Minimum free disk space in GB. Defaults to `0` (no limit). |
| `SITE_NAME` | No | Name shown in the status bar |
| `VERSION` | No | _Production only._ See `docker-compose-example.yaml` |
| `DOMAIN` | No | _Production only._ See `docker-compose-example.yaml` |
| `INSECURE_COOKIE` | No | _Local development only._ Allow session cookies over HTTP. Defaults to `false`. |
| `FRP_SERVER` |  No | _Local development only._ FRP tunnel server address. |
| `FRP_TOKEN` | No | _Local development only._ FRP tunnel authentication token. |

## Password

Generate a bcrypt hash on macOS with a password of up to 72 bytes.

```sh
htpasswd -nBC 12 '' | cut -d: -f2
```

Paste the result between single quotes in your environment file to preserve the dollar signs.

```dotenv
PASSWORD_HASH='$2y$12$...'
```

## Local development

Install Go 1.27, Streamlink and FFmpeg (including FFprobe).

```sh
cp .env.example .env.dev
mkdir -p playground/recordings
```

Set `PASSWORD_HASH` and `INSECURE_COOKIE=true` in `.env.dev` for local HTTP. Run `make dev` and open [localhost:8080](http://127.0.0.1:8080).

The server listens on all interfaces. Use a trusted network. When connecting by IP over HTTP, browsers reject the default Secure session cookie unless you set `INSECURE_COOKIE=true`.

For a development tunnel, set `FRP_SERVER` and `FRP_TOKEN` in `.env.dev` and run `make tun` with `frpc` installed.

Use `make test-web` for browser logic tests with Node.js 22 or later.

Use `make build` to build the binary, `make test` for unit tests, `make test-race` for race detection and `make test-integration` for a local HLS recording test.

## License

[MIT](LICENSE)

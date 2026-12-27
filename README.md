# Stroller

A personal web app for recording live streams.

Paste a stream URL, choose a filename and start recording. Set a timer or stop manually. Download the MP4 when you're done. Stroller saves the original audio and video.

## Environment variables

| Variable | Required | Description |
| --- | --- | --- |
| `RECORDINGS_DIR` | Yes | Directory for MP4 recordings |
| `MIN_FREE_GB` | Yes | Minimum free disk space in GB |
| `LOGIN` | Yes | Account username |
| `PASSWORD_HASH` | Yes | Bcrypt password hash |
| `SITE_NAME` | No | Name shown in the status bar |
| `DOMAIN` | No | Production only. See `docker-compose-example.yaml` |
| `INSECURE_COOKIE` | No | Allow session cookies over HTTP. Defaults to `false`. For local development.  |
| `FRP_SERVER` |  No | FRP tunnel server address. For local development. |
| `FRP_TOKEN` | No | FRP tunnel authentication token. For local development. |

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

Set `PASSWORD_HASH` and `INSECURE_COOKIE=true` in `.env.dev` for local HTTP. Run `make dev` and open [localhost:8080](http://127.0.0.1:8080). The server listens on all interfaces. Use a trusted network.

For a development tunnel, set `FRP_SERVER` and `FRP_TOKEN` in `.env.dev` and run `make tun` with `frpc` installed.

Use `make build` to build the binary, `make test` for unit tests, `make test-race` for race detection and `make test-integration` for a local HLS recording test.

## License

[MIT](LICENSE)

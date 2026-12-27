# Stroller

A personal web app for recording live streams to your server.

Paste a stream URL, choose a filename and start recording. Set a timer, change it while recording or stop manually. Download the MP4 when you're done.

Stroller saves the original audio and video without transcoding. Playback depends on your device's codec support. An interrupted recording may lose its last fragment.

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

Use `make build` to build the binary, `make test` for unit tests, `make test-race` for race detection and `make test-integration` for a local HLS recording test.

## Deployment

Copy `.env.example` to `.env` and [the Compose example](docker-compose-example.yaml) to `compose.yaml`. Set the login, password hash, free disk reserve in GB and domain. Point `RECORDINGS_DIR` at a dedicated directory writable by UID 10001.

The example uses a shared Traefik on the external `web` network. Serve the app over HTTPS and leave `INSECURE_COOKIE` unset or false. Only record trusted URLs you have permission to access.

## License

[MIT](LICENSE)

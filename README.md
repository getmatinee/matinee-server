# matinee-server

The Go backend of [Matinee](https://github.com/getmatinee/matinee). REST API, HLS transcoding, library scanning, metadata management, playback states, users and our plugin runtime. It serves `/api` on port 8080 -> the web interface is the separate [matinee-web](https://github.com/getmatinee/matinee-web) service.

## Requirements

- Go 1.27.1 or newer.
- Matinee's patched `ffmpeg` and `ffprobe` on `PATH`. The patch set is not optional: the transcode throttle drives ffmpeg cooperatively over stdin, which stock builds do not support. The recipe lives in [matinee-ffmpeg](https://github.com/getmatinee/matinee-ffmpeg).
- PostgreSQL 15 or newer only when `DATABASE_URL` points at one. No extension is needed.

## Building and running

```
go build ./cmd/server
JWT_SECRET="$(openssl rand -hex 32)" ./server
```

The build produces the `server` binary. `JWT_SECRET` is required for every startup and must contain at least 32 bytes, with no surrounding whitespace or shipped placeholder value. Keep it stable across restarts, or every session is signed out.

The database defaults to an embedded SQLite file at `/var/lib/matinee/matinee.db`, created on first start. Set `DATABASE_URL` to a `sqlite://` path to move it or to a `postgres://` URL to use PostgreSQL instead. The server creates or upgrades the schema at startup on both backends. Both backends, the accepted `DATABASE_URL` forms, the schema versions, and the `migrate-db` command that moves an existing database between them are documented in [docs/DATABASE.md](https://github.com/getmatinee/matinee/blob/main/docs/DATABASE.md).

Configuration is environment variables only. The full list with defaults is in [internal/config/config.go](internal/config/config.go) and documented under [Configuration in docs/DOCKER.md](https://github.com/getmatinee/matinee/blob/main/docs/DOCKER.md#configuration). Running from source, including the paths a development host needs, is covered in [docs/DEVELOPMENT.md](https://github.com/getmatinee/matinee/blob/main/docs/DEVELOPMENT.md).

## Container image

The `Containerfile` builds the runtime image, the patched FFmpeg comes from our published `docker.io/getmatinee/matinee-ffmpeg` image by default:

```
podman build -t matinee-backend .
```

To use a locally built FFmpeg variant instead, build its image from the matinee-ffmpeg checkout and pass it as the build argument:

```
podman build -t matinee-ffmpeg:local -f ../matinee-ffmpeg/Containerfile ../matinee-ffmpeg
podman build -t matinee-backend --build-arg FFMPEG_IMAGE=localhost/matinee-ffmpeg:local .
```

Each release is published as `docker.io/getmatinee/matinee-server` and `ghcr.io/getmatinee/matinee-server`, tagged with its version and `latest`. A merge to `main` publishes the tag `edge` for testing. The Compose files pull the release image unless `docker-compose.build.yml` builds this one from source. Deployment lives in [matinee-container](https://github.com/getmatinee/matinee-container), native packages in [matinee-rpm](https://github.com/getmatinee/matinee-rpm), [matinee-deb](https://github.com/getmatinee/matinee-deb) and [matinee-win](https://github.com/getmatinee/matinee-win).

## Development

CI runs these checks, and a change must pass them:

```
go build ./... && go vet ./...
test -z "$(gofmt -l internal/ cmd/)"
golangci-lint run ./...
go test -race ./...
```

`go test ./...` uses a temporary SQLite database and needs no service. Set `MATINEE_TEST_DATABASE_URL` to a scratch PostgreSQL URL to run the same tests against PostgreSQL, as CI does in a second job. The API surface is documented in the main repository's [docs/API.md](https://github.com/getmatinee/matinee/blob/main/docs/API.md), and the transcoding and metadata pipelines in [docs/TRANSCODING.md](https://github.com/getmatinee/matinee/blob/main/docs/TRANSCODING.md) and [docs/METADATA.md](https://github.com/getmatinee/matinee/blob/main/docs/METADATA.md). Contribution rules: the main repository's [CONTRIBUTING.md](https://github.com/getmatinee/matinee/blob/main/CONTRIBUTING.md).

## Support the project

Matinee is free software. You can support its maintenance through [GitHub Sponsors](https://github.com/sponsors/getmatinee) or [Ko-fi](https://ko-fi.com/matinee). Building the apps from source is free of charge. The phone and tablet apps cost CHF 3 once in the Apple App Store and on Google Play, and the TV app is free of charge. See [Support the project](https://github.com/getmatinee/matinee#support-the-project).

## License

AGPL-3.0-or-later.

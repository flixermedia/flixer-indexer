<div align="center">

<img src="https://raw.githubusercontent.com/flixermedia/flixer/main/resources/logo/flixer-logo.png" alt="Flixer logo" width="112" />

# Flixer Indexer

**From media files to an organized library.**

[Flixer](https://github.com/flixermedia/flixer) · [Documentation](https://docs.flixer.dev) · [Report an issue](https://github.com/flixermedia/flixer-indexer/issues)

</div>

---

> [!WARNING]
> **Under active development.** Flixer components and integration contracts may change. Review release notes before upgrading production installations.

> [!NOTE]
> **Role in Flixer:** Go worker and API service for discovering, identifying, probing, and enriching media. For an end-to-end deployment, start with [Flixer](https://github.com/flixermedia/flixer).

## Features

- **Staged ingestion:** Scan, identify, fetch metadata/artwork, probe, and upsert items via Redis/Asynq worker queues.
- **Metadata & lyrics:** TMDB, TVDB, OMDb, Fanart.tv, AniList, MusicBrainz, TheIntroDB/IntroDB, and LRCLIB/Unison, with local NFO and artwork precedence.
- **Media analysis:** FFmpeg/FFprobe inspection and trickplay thumbnail generation.
- **Incremental updates:** Folder watching, subtree scans, and size/mtime skip checks for unchanged files.

## Pipeline

```mermaid
flowchart LR
    A[scan:library] --> B[identify:item]
    B --> C[metadata:fetch]
    C --> D[images:fetch]
    D --> E[probe:item]
    E --> F[Flixer API upsert]
    E --> G[trickplay:item]
    F --> H[intro:movie]
    F --> I[intro:episode]
```

## Getting started

### Run from source

Requires Go, Redis, FFmpeg, and FFprobe alongside a compatible Flixer API:

```bash
git clone https://github.com/flixermedia/flixer-indexer.git
cd flixer-indexer
cp .env.example .env
# Set FLIXER_URL, APP_SECRET, and REDIS_ADDR
go run ./cmd/flixer-indexer
```

For Docker, use [`docker-compose.yml`](docker-compose.yml) or the main Flixer stack.

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8092` | HTTP listen port. |
| `ROLE` | `all` | `all`, `api`, or `worker`. |
| `FLIXER_URL` | `http://localhost:8083` | Core Flixer API origin. |
| `APP_SECRET` | unset | Shared HMAC signing secret. |
| `REDIS_ADDR` | `localhost:6379` | Queue Redis address. |
| `CACHE_PATH` | `./cache` | Cache root for generated assets. |
| `TRICKPLAY_ENABLED` | `true` | Enable thumbnail generation jobs. |
| `WATCH_FOLDERS` | `true` | Enable filesystem folder watching. |
| `CONCURRENCY_INTRO_MOVIES` | `2` | Movie intro-sync workers. |
| `CONCURRENCY_INTRO_EPISODES` | `4` | Episode intro-sync workers. |

Settings fetched from Flixer take precedence over environment fallbacks. See [`.env.example`](.env.example) and [`flixer-indexer-SPEC.md`](flixer-indexer-SPEC.md) for full details.

## Internal API

| Route | Function |
| --- | --- |
| `POST /api/v1/library/scans`, `/api/v1/library/refresh` | Queue scans or item refreshes. |
| `GET /api/v1/indexer/scans`, `/api/v1/indexer/stats` | Observe scan progress and metrics. |
| `GET /api/v1/indexer/tasks` | Inspect queued tasks. |
| `POST /api/v1/indexer/queues/{queue}/pause`, `/resume` | Pause or resume a queue. |
| `GET, POST /api/v1/indexer/concurrency` | Manage worker concurrency. |
| `POST /api/v1/settings/reload` | Refresh settings from Flixer. |

All internal routes require timestamped HMAC signatures; keep this service off public networks.

## Ecosystem

Part of the [Flixer](https://github.com/flixermedia/flixer) platform. See the [ecosystem guide](https://docs.flixer.dev/ecosystem) for all services.

## Contributing

Bug reports, pull requests, and documentation improvements are welcome. Open an [issue](https://github.com/flixermedia/flixer-indexer/issues) or submit a pull request.

## Licence

Check the applicable licence for this component before redistributing it.

---

<div align="center">

**Your media. Your server. Your rules.**

</div>

<a href="https://www.navidrome.org"><img src="resources/logo-192x192.png" alt="Navidrome logo" title="navidrome" align="right" height="60px" /></a>

# Navidrome Music Server &nbsp;[![Tweet](https://img.shields.io/twitter/url/http/shields.io.svg?style=social)](https://twitter.com/intent/tweet?text=Tired%20of%20paying%20for%20music%20subscriptions%2C%20and%20not%20finding%20what%20you%20really%20like%3F%20Roll%20your%20own%20streaming%20service%21&url=https://navidrome.org&via=navidrome)

[![Last Release](https://img.shields.io/github/v/release/navidrome/navidrome?logo=github&label=latest&style=flat-square)](https://github.com/navidrome/navidrome/releases)
[![Build](https://img.shields.io/github/actions/workflow/status/navidrome/navidrome/pipeline.yml?branch=master&logo=github&style=flat-square)](https://nightly.link/navidrome/navidrome/workflows/pipeline/master)
[![Downloads](https://img.shields.io/github/downloads/navidrome/navidrome/total?logo=github&style=flat-square)](https://github.com/navidrome/navidrome/releases/latest)
[![Docker Pulls](https://img.shields.io/endpoint?url=https%3A%2F%2Fwww.navidrome.org%2Fbadges%2Fcontainer-downloads.json&logo=docker&label=pulls&style=flat-square)](https://hub.docker.com/r/navidrome/navidrome)
[![Dev Chat](https://img.shields.io/discord/671335427726114836?logo=discord&label=discord&style=flat-square)](https://discord.gg/xh7j7yF)
[![Subreddit](https://img.shields.io/reddit/subreddit-subscribers/navidrome?logo=reddit&label=/r/navidrome&style=flat-square)](https://www.reddit.com/r/navidrome/)
[![Contributor Covenant](https://img.shields.io/badge/Contributor%20Covenant-v2.0-ff69b4.svg?style=flat-square)](CODE_OF_CONDUCT.md)
[![Gurubase](https://img.shields.io/badge/Gurubase-Ask%20Navidrome%20Guru-006BFF?style=flat-square)](https://gurubase.io/g/navidrome)

English / [简体中文](./README-CN.md)

# Navidrome 0.65 Custom Build Changelog (`v0.65.0-video-lyrics`)

This fork is built on top of Navidrome 0.65. Without requiring changes to third-party clients or breaking the official WebUI and standard protocols, it enhances **cross-client bilingual word-synced lyrics**, **video direct play and real-time spatial audio (Dolby Atmos / AC-4) streaming**, and **per-track embedded cover art priority with blurred 1:1 padding for non-square video covers**.

## Highlights

| Module | Problem Solved | Key Implementation |
| :--- | :--- | :--- |
| **Cross-Client Bilingual Word-Synced Lyrics** | Feishin reads `/api/song` and loses word-level timing; Amcfy Music requests `/rest/getLyricsBySongId` without `enhanced=true` and falls back to line-only lyrics | Native API middleware reconstructs 3-digit millisecond ELRC with interleaved translations for Feishin; Subsonic adds an `amcfy` branch emitting 2-digit centisecond ELRC plus `cueLine`; DS Cloud and standard OpenSubsonic v2 clients remain unaffected |
| **Video Direct Play & Spatial Audio Streaming** | Video files risk unnecessary audio transcoding; audio-only `.mp4` containers are hard to distinguish from real videos; non-native clients cannot decode Atmos / AC-4 directly and live transcoded streams lack HTTP Range support | Caches container probes to force `raw` direct play for true videos; passes raw spatial bitstreams to native clients (Feishin / mpv) while rendering 2ch/48kHz binaural fMP4 (`audio/mp4`) with live `206` Range, fast tail probes, and idle reuse for non-native clients; materializes short AAC transcodes (`<= 1800s`) for full seeking |
| **Embedded Cover Priority & Video Blur-Padding** | Track lists in compilations or multi-art albums fail to prioritize each track's embedded cover; 16:9 video artwork gets cropped or stretched in square UIs | Keeps `EnableMediaFileCoverArt = true` by default so tracks with embedded art return `mf-*` while albums still prioritize folder art; extracts video frames when embedded art is absent and pads non-square video covers to 1:1 using pure-Go blurred margins |

---

## 1. Cross-Client Bilingual Word-Synced Lyrics

### Request Routing & Conversion Flow

```mermaid
flowchart TD
    A["Audio / Sidecar Lyrics<br/>LRC / ELRC / TTML"] --> B["model/lyrics_lrc.go<br/>parseLRCList"]
    B --> B1["appendTranslationLines<br/>Extract continuation and same-timestamp translations"]
    B1 --> B2["finalizeLRC<br/>Persist main + translation tracks"]
    B2 --> DB[("SQLite media_file.lyrics<br/>Structured JSON + word cues")]

    DB --> NAPI["Native API<br/>GET /api/song · /api/song/id · /api/queue"]
    DB --> SAPI["Subsonic API<br/>GET /rest/getLyricsBySongId"]

    NAPI --> MW{"feishinClientMiddleware<br/>User-Agent contains feishin?"}
    MW -- "Yes" --> NF["formatNativeLyricsForFeishin<br/>Rebuild ELRC (mm:ss.mmm)<br/>Interleave same-timestamp translation into main"]
    NF --> C1["Feishin Desktop<br/>Bilingual word-synced lyrics"]
    MW -- "No" --> RAW["Unmodified native JSON"]
    RAW --> C0["Navidrome WebUI / Other Native Clients"]

    SAPI --> ROUTE{"buildLyricsListForClient<br/>Route by enhanced flag and client"}
    ROUTE -- "enhanced=true or test client" --> SV2["buildLyricsList<br/>Standard OpenSubsonic v2 tracks + cueLine"]
    ROUTE -- "client == feishin" --> SF["buildFeishinLyricsList<br/>ELRC (mm:ss.mmm) + _BREAK_ merge"]
    ROUTE -- "client contains amcfy" --> SA["buildAmcfyLyricsList<br/>ELRC (mm:ss.xx) + cueLine + interleaved lines"]
    ROUTE -- "Other v1 clients" --> SV1["buildBilingualV1LyricsList<br/>Plain-text same-timestamp interleaved lines"]

    SF --> C1B["Feishin Sidecar Lyrics Fallback"]
    SA --> C2["Amcfy Music<br/>Bilingual word-synced lyrics"]
    SV1 --> C3["DS Cloud / Standard Subsonic v1 Clients"]
    SV2 --> C4["Standard OpenSubsonic v2 Clients"]
```

### Key Changes

* **Bilingual ELRC Parsing Refactor (`model/lyrics_lrc.go`, `model/lyrics_parse.go`)**
  * Supports both untimed continuation-line translations and same-timestamp bilingual lines, storing translations as separate `translation` tracks while preserving per-word `cue` timings.
  * Extracted `appendTranslationLines` and `finalizeLRC` from `parseLRCList` to keep cyclomatic complexity clean and maintainable.
* **Feishin Native API Adapter (`server/nativeapi/songs.go`, `native_api.go`, `queue.go`)**
  * Mounts `feishinClientMiddleware` on protected routes, wraps `/song` with `newSongRepository(api.ds)`, and applies the same transformation in `getQueue` so restored playback queues receive properly formatted lyrics.
  * Only when `User-Agent` matches `feishin`, reconstructs `<mm:ss.mmm>` word tags back into `line[].value` and interleaves the preferred (Chinese-first) translation track; plain lyrics without cues or translations short-circuit with zero overhead.
* **Subsonic Client Routing (`server/subsonic/lyrics.go`)**
  * When `enhanced=true` is omitted, `buildLyricsListForClient` dispatches to `buildFeishinLyricsList`, `buildAmcfyLyricsList`, or `buildBilingualV1LyricsList`.
  * Added `buildAmcfyLyricsList`, `formatELRCTimestamp2`, and `formatLineAsELRCWith` to emit both 2-digit `<mm:ss.xx>` ELRC inline tags and OpenSubsonic v2 `cueLine` arrays with same-timestamp interleaved translations for Amcfy Music.
  * Updated `buildFeishinLyricsList` to merge consecutive same-timestamp lines with `_BREAK_` for sidecar lyric compatibility.

---

## 2. Video Direct Play, Spatial Audio Rendering & Live fMP4 Streaming

### Decision & Streaming Pipeline

```mermaid
flowchart TD
    REQ["Stream Request<br/>decider.MakeDecision / mediaStreamer.NewStream"] --> VCHK{"MediaType == video or<br/>video container suffix (mp4/mov/mkv etc.)?"}
    VCHK -- "Yes" --> PROBE["ProbeMedia cached in videoProbeCache<br/>Distinguish true video from audio-only containers"]
    PROBE --> HASVID{"VideoCodec present?"}
    HASVID -- "Yes, true video" --> RAW_V["Force CanDirectPlay = true / format = raw<br/>os.Open direct serving with full Seek and 206 Range"]

    VCHK -- "No" --> ACODEC["Resolve authoritative audio codec<br/>Prefer ProbeData / live probe result"]
    HASVID -- "No, audio-only container" --> ACODEC

    ACODEC --> SPCHK{"Spatial audio codec<br/>e.g. EAC-3 JOC / AC-4?"}
    SPCHK -- "Yes" --> MPVCHK{"Spatial MPV renderer available?"}
    MPVCHK -- "No" --> RAW_SP["Force CanDirectPlay = true / format = raw<br/>Direct bitstream passthrough"]
    MPVCHK -- "Yes" --> CLIENTCHK{"Native spatial client<br/>Client / UA contains feishin or mpv?"}
    CLIENTCHK -- "Yes" --> RAW_SP
    CLIENTCHK -- "No, e.g. WebUI / mobile" --> SP_TR["Auto-transcode to binaural 2ch · 48kHz AAC-in-fMP4<br/>Output format m4a (audio/mp4)<br/>Cache key includes Output/Engine/Mode/Dialogue/HRTF"]

    SP_TR --> LIFE["Spatial Lifecycle Management<br/>activeSpatial ref-count + 2s idle grace period<br/>Cancels idle tracks and caps active jobs per user"]
    LIFE --> FMP4["Stream.Serve Live fMP4 Delivery<br/>HEAD returns estimated size · Range via serveLiveFMP4Range<br/>Tail probe <=256B zero-padded · MP4 free box padding"]

    SPCHK -- "No, standard audio" --> NORM{"Standard direct play or transcode decision"}
    NORM -- "raw direct play" --> RAW_A["os.Open direct passthrough"]
    NORM -- "transcode" --> MAT{"Non-spatial AAC with<br/>duration <= 1800s and non-seekable?"}
    MAT -- "Yes" --> TMP["materializeSeekableStream<br/>Buffer to temp file for full http.ServeContent seeking"]
    MAT -- "No" --> PIPE["Standard chunked streaming with Flush"]
```

### Key Changes

* **Video Container Probing & Direct Play (`core/stream/decider.go`, `core/stream/media_streamer.go`)**
  * Added `isVideoContainerSuffix` (`mp4`, `m4v`, `mov`, `mkv`, `webm`, `avi`, `flv`, `wmv`, `ts`, `m2ts`, `mpg`, `mpeg`, `ogv`) and `videoProbeCache` keyed by `mf.ID + UpdatedAt`.
  * Uses `ProbeMedia` to separate true video streams from audio-only `.mp4` containers: true videos always bypass audio transcoding (`CanDirectPlay = true`, `format = "raw"`), while audio-only containers pass their probed audio codec into normal/spatial audio decision logic.
* **Spatial Audio Routing & Binaural Rendering (`core/stream/decider.go`, `core/stream/media_streamer.go`)**
  * When the spatial MPV renderer is unavailable, spatial codecs fall back to `raw` direct play.
  * When available, `isNativeSpatialClient` detects `feishin` and `mpv` clients for raw bitstream passthrough, whereas non-native clients requesting `raw` are transparently routed to 2-channel 48kHz binaural AAC-in-fMP4 (`m4a`, `audio/mp4`).
  * `computeTranscodedStream` and `computeBitrate` lock spatial-to-AAC output to 2 channels at 48kHz and apply lossless-style target bitrate selection.
  * `streamJob.Key()` embeds `SpatialOutput`, `SpatialEngine`, `SpatialMode`, `SpatialDialogueEnhancement`, and the `SpatialHRTF` basename into the transcode cache key to avoid stale cache hits after configuration changes.
* **Spatial Lifecycle Control & Live fMP4 Range Serving (`core/stream/media_streamer.go`)**
  * Tracks active spatial jobs with reader reference counting and a 2-second idle grace window (`spatialIdleCancelGrace`) so brief HTTP Range reconnects reuse the running transcode; `cancelIdleOtherSpatial` cleans up idle jobs on track switches and caps concurrent active spatial jobs per user.
  * Live non-seekable `m4a` (fMP4) streams compute deterministic total sizes (`estimatedFMP4Size`), answer `HEAD` with `Accept-Ranges: bytes`, and serve single byte ranges (`206 Partial Content`) via `serveLiveFMP4Range`: tail probes (`total - start <= 256`) return immediate zero padding to prevent EOF stalls, chunks flush immediately with `X-Accel-Buffering: no`, and short remainders are padded with valid MP4 `free` boxes (`writeMP4FreePadding`).
  * Non-spatial, non-seekable AAC transcodes up to 30 minutes (`<= 1800s`) are materialized to temporary files (`materializeSeekableStream`) so `http.ServeContent` provides full seeking and Range support, with automatic cleanup on close.

---

## 3. Embedded Cover Priority & Video Blur-Padding

### Artwork Resolution & Padding Flow

```mermaid
flowchart TD
    REQ["Cover Art Request<br/>Subsonic / Native / Jellyfin API"] --> PARSE["parseArtworkID<br/>Identify entity kind"]

    PARSE -- "Album al-*" --> ALB["resolveAlbum<br/>Walk CoverArtPriority"]
    ALB --> ALB_DIR{"Folder image<br/>cover.* / folder.* / front.*"}
    ALB_DIR -- "Hit" --> RET_ALB["Serve folder album art"]
    ALB_DIR -- "Miss" --> ALB_EMB{"embedded<br/>First track or fallback video path"}
    ALB_EMB -- "Hit" --> RET_ALB
    ALB_EMB -- "Miss" --> ALB_EXT{"external agents<br/>Skipped for *MV视频* virtual album"}
    ALB_EXT --> RET_ALB

    PARSE -- "Track / Video mf-*" --> MF_CHK{"mf.IsVideo() is true<br/>or HasCoverArt and EnableMediaFileCoverArt=true?"}
    MF_CHK -- "No" --> FALLBACK["Fallback DiscCoverArtID -> AlbumCoverArtID"]
    FALLBACK --> ALB

    MF_CHK -- "Yes" --> CACHE{"Valid Hash in item_artwork?"}
    CACHE -- "Hit" --> RET_MF["Serve cached artwork"]
    CACHE -- "Miss / Stale" --> EXTRACT["provisionalEmbedded / resolveMediaFile<br/>Live extract and enqueue worker"]

    EXTRACT --> ISVID{"Is video file<br/>model.IsVideoFile?"}
    ISVID -- "Audio" --> AUD_EXT["fromTag -> fromFFmpegTag<br/>Extract track's own embedded cover"]
    AUD_EXT --> RET_AUD["Serve embedded track art<br/>Fallback to disc/album on failure"]

    ISVID -- "Video" --> VID_EXT["fromFFmpegTag -> fromFFmpegVideoFrame<br/>Prefer embedded art, fallback to video frame"]
    VID_EXT --> PAD{"padNonSquareWithBlur<br/>Aspect delta within 2%?"}
    PAD -- "Yes, already square" --> RET_VID["Pass through original bytes untouched"]
    PAD -- "No, e.g. 16:9 frame" --> BLUR["Downsample 180x180 -> 3-pass Box Blur (r=5)<br/>-> Bilinear upscale background -> Center original<br/>-> Encode 1:1 JPEG (Quality 92)"]
    BLUR --> RET_VID
```

### Key Changes

* **Per-Track Embedded Cover Art Priority (`model/mediafile.go`, `core/artwork/artwork.go`, `resolve.go`, `conf/configuration.go`)**
  * Keeps `EnableMediaFileCoverArt = true` by default without relying on the `Compilation` tag: any track with embedded artwork (`HasCoverArt == true`) resolves via `mf-*` to show its own embedded cover in track lists while falling back cleanly to disc/album art if unavailable; albums (`al-*`) continue prioritizing folder `cover.*` images.
  * Video items (`mf.IsVideo()`) bypass the `EnableMediaFileCoverArt` gate so video covers always resolve per item, and `MediaFiles.ToAlbum()` falls back `EmbedArtPath` to a video file when no audio track carries embedded art.
* **Pure-Go Blurred 1:1 Padding for Video Covers (`core/artwork/blur_pad.go`, `core/artwork/resolve.go`)**
  * Video artwork tries `fromFFmpegTag` first and falls back to `fromFFmpegVideoFrame`, then runs `padNonSquareWithBlur`: images already square within 2% pass through without re-encoding, while non-square covers are centered uncropped on a 1:1 canvas filled with a 3-pass box-blurred background.
  * `resolveAlbum` skips external artwork agents for the virtual MV album `*MV视频*` (`model.MVVirtualAlbumName`).

---

## 4. Modified & Added Files

| File Path | Change | Description |
| :--- | :--- | :--- |
| `server/nativeapi/songs.go` | Added | `feishinClientMiddleware`, `songRepository`, and Feishin ELRC lyric reconstruction with interleaved translations |
| `server/nativeapi/native_api.go` | Modified | Registers Feishin middleware and custom `/song` repository |
| `server/nativeapi/queue.go` | Modified | Applies Feishin lyric conversion to playback queue responses |
| `server/subsonic/lyrics.go` | Modified | Client-aware Subsonic lyric routing, Amcfy Music `buildAmcfyLyricsList` (2-digit ELRC + `cueLine`), and Feishin `_BREAK_` merging |
| `model/lyrics_lrc.go` / `model/lyrics_parse.go` | Modified | Enhanced bilingual word-synced LRC parsing and helper extraction for complexity reduction |
| `core/stream/decider.go` | Modified | Cached video container probing and direct play, spatial audio passthrough and 2ch/48kHz binaural AAC decision rules |
| `core/stream/media_streamer.go` | Modified | Video raw streaming, spatial client routing and lifecycle/concurrency management, live fMP4 HTTP Range serving with `free` box padding, and seekable temp-file materialization for short AAC streams |
| `core/artwork/blur_pad.go` | Added | Pure-Go 1:1 blurred margin padding for non-square video artwork |
| `core/artwork/resolve.go` / `artwork.go` | Modified | Video embedded/frame extraction with blur-padding, virtual MV album external-agent skip, and per-track embedded art resolution/fallback |
| `model/mediafile.go` | Modified | Video media type, virtual MV album constant, and video/track `CoverArtID()` and album fallback logic |
| `core/ffmpeg/ffmpeg.go`, `scanner/phase_1_folders.go`, `server/subsonic/media_retrieval.go` | Modified | Video frame/media probing, scan folder/title cleanup, and Subsonic video/artwork retrieval support |

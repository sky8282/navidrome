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

# Navidrome 0.65 Custom Build Changelog (`v0.65`)

This fork is built on top of Navidrome 0.65. Without requiring changes to third-party clients or breaking the official WebUI and standard protocols, it enhances **cross-client bilingual word-synced lyrics**, **video direct play and backend `mpv` real-time spatial audio transcoding (AC-3 JOC / AC-4 A-JOC / AC-4 IMS)**, and **per-track embedded cover art priority with blurred 1:1 padding for non-square video covers**.</br></br>Companion spatial audio `mpv` build: https://github.com/sky8282/mpv-openJOC

## Highlights

| Module | Problem Solved | Key Implementation |
| :--- | :--- | :--- |
| **Cross-Client Bilingual Word-Synced Lyrics** | Feishin reads `/api/song` and loses word-level timing; Amcfy Music requests `/rest/getLyricsBySongId` without `enhanced=true` and falls back to line-only lyrics | Native API middleware reconstructs 3-digit millisecond ELRC with interleaved translations for Feishin; Subsonic adds an `amcfy` branch emitting 2-digit centisecond ELRC plus `cueLine`; DS Cloud and standard OpenSubsonic v2 clients remain unaffected |
| **Video Direct Play & Backend `mpv` Spatial Audio Transcoding** | Video files risk unnecessary audio transcoding; audio-only `.mp4` containers are hard to distinguish from real videos; stock FFmpeg and Web/mobile clients cannot decode or render AC-3 JOC, AC-4 A-JOC, or AC-4 IMS, and live transcoded streams lack HTTP Range support | Caches container probes to force `raw` direct play for true videos; passes raw spatial bitstreams to native clients (Feishin / mpv); automatically invokes backend `mpv-openJOC` for non-native clients to render 2ch/48kHz binaural audio into live fMP4 (`audio/mp4`) with `206` Range, fast tail probes, and idle process reuse; materializes short AAC transcodes (`<= 1800s`) for full seeking |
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

## 2. Video Direct Play, Backend `mpv` Spatial Audio Transcoding & Live fMP4 Streaming

### Supported Spatial Audio Formats

Stock FFmpeg strips JOC spatial object metadata from AC-3 JOC (degrading it to plain 5.1) and cannot natively decode AC-4 bitstreams. By integrating the custom [`mpv-openJOC`](https://github.com/sky8282/mpv-openJOC) build as a backend spatial audio decoding and rendering engine, this fork uniformly supports all three mainstream spatial audio formats:

| Format | Full Name & Characteristics | Native Clients (Feishin / mpv) | Non-Native Clients (WebUI / Mobile) |
| :--- | :--- | :--- | :--- |
| **AC-3 JOC** (E-AC-3 JOC) | Dolby Digital Plus with Joint Object Coding (mainstream Dolby Atmos streaming format: 5.1 bed + JOC spatial object metadata) | Raw bitstream passthrough for local decoding, spatial rendering, and 3D visualization | Backend `mpv-openJOC` decodes spatial objects and renders 2ch/48kHz binaural live fMP4 (`m4a`) |
| **AC-4 A-JOC** | Dolby AC-4 Advanced Joint Object Coding (next-gen Dolby spatial audio carrying channel beds and object-level spatial metadata) | Raw bitstream passthrough for local decoding, spatial rendering, and 3D visualization | Backend `mpv-openJOC` decodes spatial objects and renders 2ch/48kHz binaural live fMP4 (`m4a`) |
| **AC-4 IMS** | Dolby AC-4 Immersive Stereo (headphone-oriented immersive stereo presentation with built-in spatialized/binauralized soundstage) | Raw bitstream passthrough for local decoding | Backend `mpv-openJOC` decodes immersive stereo and muxes 2ch/48kHz live fMP4 (`m4a`) |

### Decision & Backend `mpv` Transcoding Pipeline

```mermaid
flowchart TD
    REQ["Stream Request<br/>decider.MakeDecision / mediaStreamer.NewStream"] --> VCHK{"MediaType == video or<br/>video container suffix (mp4/mov/mkv etc.)?"}
    VCHK -- "Yes" --> PROBE["ProbeMedia cached in videoProbeCache<br/>Distinguish true video from audio-only containers"]
    PROBE --> HASVID{"VideoCodec present?"}
    HASVID -- "Yes, true video" --> RAW_V["Force CanDirectPlay = true / format = raw<br/>os.Open direct serving with full Seek and 206 Range"]

    VCHK -- "No" --> ACODEC["Resolve authoritative audio codec<br/>Prefer ProbeData / live probe result"]
    HASVID -- "No, audio-only container" --> ACODEC

    ACODEC --> SPCHK{"Spatial audio codec<br/>AC-3 JOC / AC-4 A-JOC / AC-4 IMS?"}
    SPCHK -- "Yes" --> MPVCHK{"Backend spatial mpv (mpv-openJOC) available?"}
    MPVCHK -- "No" --> RAW_SP["Force CanDirectPlay = true / format = raw<br/>Direct bitstream passthrough"]
    MPVCHK -- "Yes" --> CLIENTCHK{"Native spatial client<br/>Client / UA contains feishin or mpv?"}
    CLIENTCHK -- "Yes" --> RAW_SP
    CLIENTCHK -- "No, e.g. WebUI / mobile" --> SP_TR["Spawn backend mpv-openJOC spatial transcode<br/>Apply SpatialOutput / Engine / Mode / Dialogue / HRTF<br/>Render 2ch · 48kHz binaural PCM -> AAC-in-fMP4 (m4a)"]

    SP_TR --> LIFE["Fixed-Stride fMP4 Segment Cache & Producer Lifecycle<br/>Sparse .m4a + .meta bitmap · On-demand --hr-seek=yes + 0.256s pre-roll<br/>Rewrites moof mfhd/tfdt · Stops at cached segments · 2s idle grace · LRU eviction"]
    LIFE --> FMP4["Stream.Serve fMP4 Delivery<br/>Completed cache -> http.ServeContent direct disk read<br/>Partial cache -> serveSpatialSegRange / Full · Tail <=256B zero-padded · free box padding"]

    SPCHK -- "No, standard audio" --> NORM{"Standard direct play or transcode decision"}
    NORM -- "raw direct play" --> RAW_A["os.Open direct passthrough"]
    NORM -- "transcode" --> MAT{"Non-spatial AAC with<br/>duration <= 1800s and non-seekable?"}
    MAT -- "Yes" --> TMP["materializeSeekableStream<br/>Buffer to temp file for full http.ServeContent seeking"]
    MAT -- "No" --> PIPE["Standard chunked streaming with Flush"]
```

### Key Changes

* **Video Container Probing & Direct Play (`core/stream/decider.go`, `core/stream/media_streamer.go`)**
  * Added `isVideoContainerSuffix` (`mp4`, `m4v`, `mov`, `mkv`, `webm`, `avi`, `flv`, `wmv`, `ts`, `m2ts`, `mpg`, `mpeg`, `ogv`) and `videoProbeCache` keyed by `mf.ID + UpdatedAt`.
  * Uses `ProbeMedia` to separate true video streams from audio-only `.mp4` containers: true videos always bypass audio transcoding (`CanDirectPlay = true`, `format = "raw"`), while audio-only `.mp4`/`.m4a` containers pass their probed audio codec (e.g. `eac3`, `ac4`) into normal or spatial audio decision logic.
* **Backend `mpv` (`mpv-openJOC`) Spatial Transcoding & Client Routing (`core/stream/decider.go`, `core/stream/media_streamer.go`, `core/ffmpeg/ffmpeg.go`)**
  * **Dual-path routing & WebUI decision priority**: When `mpv-openJOC` is unavailable on the server, all AC-3 JOC, AC-4 A-JOC, and AC-4 IMS tracks fall back to `raw` direct play. When available, `isNativeSpatialClient` detects native spatial clients (`feishin`, `mpv`) for raw bitstream passthrough; for WebUI and other OpenSubsonic `/rest/getTranscodeDecision` clients, `MakeDecision` prioritizes the client's `aac` transcoding profile (with a synthetic `mp4/aac` fallback) instead of selecting earlier non-AAC profiles such as `opus`, preventing AC-3 JOC degradation or AC-4 playback failure in stock FFmpeg. In `NewStream`, all non-native spatial requests (whether `raw` or non-`aac` formats like `opus`/`mp3`) are transparently normalized onto the backend `mpv` AAC/fMP4 pipeline.
  * **Backend `mpv` decoding & binaural rendering**: The backend launches `mpv-openJOC` to decode AC-3 JOC, AC-4 A-JOC, and AC-4 IMS bitstreams, renders 2-channel 48kHz binaural/immersive audio according to server spatial settings, and muxes it into live streaming AAC-in-fMP4 (`m4a`, `Content-Type: audio/mp4`) for zero-plugin playback in browsers and mobile apps.
  * **Parameter-isolated caching & bitrate policy**: `computeTranscodedStream` and `computeBitrate` lock spatial-to-AAC output to 2ch / 48kHz and apply lossless-style target bitrate caps. `streamJob.Key()` embeds `SpatialOutput`, `SpatialEngine`, `SpatialMode`, `SpatialDialogueEnhancement`, the `SpatialHRTF` filename (or `builtin`), and the `SpatialMPVArgs` hash into the cache key so changing engines, modes, dialogue enhancement, HRTF profiles, or custom `mpv` flags never hits stale cached audio.
* **Fixed-Stride fMP4 On-Demand Seeking, In-Place Segment Disk Caching & Lifecycle (`core/stream/spatial_cache.go`, `core/stream/media_streamer.go`, `core/ffmpeg/ffmpeg.go`)**
  * **On-demand seek rendering without restarting from `00:00`**: Each 48kHz spatial fMP4 stream uses a fixed-size header (`ftyp + moov + sidx`) and deterministic segment stride (`49152` samples / `1.024s` per `moof+mdat+free` segment). Seeking into an uncached byte range maps directly to the target segment index, launches `mpv` with `--hr-seek=yes` plus a `0.256s` pre-roll discard (`skipBytesWriter`) to prevent seek clicks, and rewrites each `moof`'s `mfhd.sequence_number` and `tfdt.baseMediaDecodeTime` (`newFMP4SeekPatcher` / `patchFMP4Moof`) to align seamlessly with the `sidx` timeline.
  * **Bitmap-tracked in-place sparse disk cache**: `spatialSegCache` persists rendered headers and segments in-place into a sparse `.m4a` file accompanied by a `.meta` segment bitmap under `<CacheFolder>/transcoding/spatial` (surviving restarts with `TranscodingCacheSize`-bounded LRU eviction). Reads inside already-rendered ranges are served directly from disk without spawning `mpv`; producers filling uncached gaps automatically stop as soon as they reach an already-cached segment; once all segments are filled, the file is promoted to complete status and served directly via `http.ServeContent` with zero-CPU seeking.
  * **Process reuse & leak prevention**: Reader ref-counting plus a 2-second idle grace window (`spatialIdleCancelGrace`) lets brief mobile Range reconnects reuse the active `mpv` producer without discarding already-cached segments; `cancelIdleOtherSpatial` and `spatialSegCache.cancelOthers` promptly terminate idle jobs on track switches and cap concurrent active spatial jobs per user.
  * **Live fMP4 HTTP Range fallback & short standard AAC seeking**: For non-48kHz, non-zero offset, or Windows streams, `serveLiveFMP4Range` preserves deterministic total sizes (`estimatedFMP4Size`), `HEAD` `Accept-Ranges: bytes`, immediate zero-padded tail probes (`total - start <= 256`), `X-Accel-Buffering: no` chunked flushing, and MP4 `free` box padding (`writeMP4FreePadding`). Non-spatial, non-seekable AAC transcodes up to 30 minutes (`<= 1800s`) are materialized to temporary files (`materializeSeekableStream`) for full `http.ServeContent` seeking with automatic cleanup on close.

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
| `core/stream/decider.go` | Modified | Cached video container probing and direct play, spatial audio passthrough, and `aac`-first (with `mp4/aac` fallback) 2ch/48kHz binaural transcoding decisions so WebUI routes spatial tracks to `mpv-openJOC` instead of `opus`/stock FFmpeg |
| `core/stream/spatial_cache.go` | Added | Fixed-stride fMP4 in-place sparse `.m4a` + `.meta` bitmap segment cache, on-demand gap-filling `mpv` producer scheduling with stop-on-cached-segment, 2s idle grace cancellation, and LRU disk eviction |
| `core/stream/media_streamer.go` | Modified | Video raw streaming, spatial client routing (raw passthrough for native clients; unified `aac`/`mpv` normalization for non-native `raw` and non-`aac` requests), integration with `spatialSegCache` (`serveSpatialSegRange` / `serveSpatialSegFull` and direct `http.ServeContent` for completed caches), live fMP4 HTTP Range fallback with `free` box padding, and seekable temp-file materialization for short AAC streams |
| `core/artwork/blur_pad.go` | Added | Pure-Go 1:1 blurred margin padding for non-square video artwork |
| `core/artwork/resolve.go` / `artwork.go` | Modified | Video embedded/frame extraction with blur-padding, virtual MV album external-agent skip, and per-track embedded art resolution/fallback |
| `model/mediafile.go` | Modified | Video media type, virtual MV album constant, and video/track `CoverArtID()` and album fallback logic |
| `core/ffmpeg/ffmpeg.go`, `scanner/phase_1_folders.go`, `server/subsonic/media_retrieval.go` | Modified | Spatial codec detection (AC-3 JOC / AC-4 A-JOC / AC-4 IMS), backend `mpv-openJOC` transcoding with fixed-stride `sidx` fMP4 muxing, `--hr-seek=yes` + `0.256s` pre-roll seek mode and `moof` `mfhd`/`tfdt` patching, video frame/media probing, scan folder/title cleanup, and Subsonic video/artwork retrieval support |

## AC4-AJOC

<img width="3960" height="2254" alt="AC4-AJOC" src="https://github.com/user-attachments/assets/c9d5c512-44ec-4d93-b3bd-1d8c00f9296b" />

---

## AC3JOC

<img width="3960" height="2254" alt="AC3JOC" src="https://github.com/user-attachments/assets/a1498a98-5dfe-4b17-8aa4-33af02e80f49" />

---

## MV+AC3JOC
- MV+AC3JOC-歌词
<img width="3960" height="2254" alt="MV+AC3JOC-歌词" src="https://github.com/user-attachments/assets/6f044171-b404-4fda-a46f-6e40c17d62f6" />

- MV+AC3JOC-可视化
<img width="2500" height="1350" alt="MV+AC3JOC-可视化" src="https://github.com/user-attachments/assets/0b225e5c-3354-4eb5-9b98-80c33ca1fe4f" />


- MV+AC3JOC-网易云评论
<img width="3960" height="2254" alt="MV+AC3JOC-网易云评论" src="https://github.com/user-attachments/assets/01e9595e-27b2-44ea-8ff6-287e96a3f299" />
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

[English](./README.md) / 简体中文

# Navidrome 0.65 定制版修改说明（`v0.65.0-video-lyrics`）

本分支基于 Navidrome 0.65 定制，在不修改第三方客户端源码、保持官方 WebUI 与原有协议兼容的前提下，重点增强了**跨端双语逐字歌词**、**视频直出与空间音频（Dolby Atmos / AC-4）实时转码流式分发**，以及**全曲目内嵌封面优先与视频封面高斯模糊方图填充**能力。

## 核心改动一览

| 模块 | 解决的问题 | 关键实现 |
| :--- | :--- | :--- |
| **跨端双语逐字歌词** | Feishin 读取原生 `/api/song` 缺少逐字时间标签；箭头音乐（Amcfy Music）请求 `/rest/getLyricsBySongId` 不带 `enhanced=true` 退化为逐行 | 原生 API 针对 Feishin 拦截还原 3 位毫秒 ELRC 并交错翻译轨；Subsonic 新增 `amcfy` 分支输出 2 位厘秒 ELRC 与 `cueLine`；保留 DS Cloud 与标准 OpenSubsonic v2 行为 |
| **视频直出与空间音频流媒体** | 视频文件易被误判转码；含空间音频的 `.mp4` 与真视频难以区分；非原生空间音频客户端无法直接解码 Atmos / AC-4 且实时转码流缺乏 HTTP Range 支持 | 探测视频容器并缓存结果，真视频强制 `raw` 直出；原生客户端（Feishin / mpv）直出空间音频，非原生客户端自动双耳渲染为 2ch/48kHz fMP4（`audio/mp4`）并提供实时 `206` Range、尾部探针快速响应与连接复用；30 分钟内普通 AAC 转码落盘支持完整 Seek |
| **内嵌封面优先与视频方图填充** | 合集或单曲列表未能优先展示曲目自身内嵌封面；16:9 等非方图视频封面在方图 UI 中被裁切或拉伸 | 默认开启 `EnableMediaFileCoverArt = true` 使所有带内嵌封面的曲目优先返回自身 `mf-*` 封面，专辑仍优先目录图；视频封面缺失时回退抽取视频帧，并通过纯 Go 高斯模糊算法填充为 1:1 方图 |

---

## 一、跨端双语逐字歌词兼容

### 请求分发与歌词转换流程

```mermaid
flowchart TD
    A["音频 / 外挂歌词文件<br/>LRC / ELRC / TTML"] --> B["model/lyrics_lrc.go<br/>parseLRCList 解析"]
    B --> B1["appendTranslationLines<br/>提取续行与同时间戳翻译轨"]
    B1 --> B2["finalizeLRC<br/>按主轨 + translation 轨落库"]
    B2 --> DB[("SQLite media_file.lyrics<br/>结构化 JSON + 逐字 cue")]

    DB --> NAPI["原生接口<br/>GET /api/song · /api/song/id · /api/queue"]
    DB --> SAPI["Subsonic 接口<br/>GET /rest/getLyricsBySongId"]

    NAPI --> MW{"feishinClientMiddleware<br/>User-Agent 是否含 feishin?"}
    MW -- "是" --> NF["formatNativeLyricsForFeishin<br/>cue 还原 ELRC (mm:ss.mmm)<br/>translation 同时间戳交错并入主轨"]
    NF --> C1["Feishin 桌面端<br/>原文 + 译文双语逐字高亮"]
    MW -- "否" --> RAW["保持原生 JSON 输出"]
    RAW --> C0["Navidrome WebUI / 其他原生客户端"]

    SAPI --> ROUTE{"buildLyricsListForClient<br/>按 enhanced 与 client 分流"}
    ROUTE -- "enhanced=true 或测试客户端" --> SV2["buildLyricsList<br/>标准 OpenSubsonic v2 多轨 + cueLine"]
    ROUTE -- "client == feishin" --> SF["buildFeishinLyricsList<br/>ELRC (mm:ss.mmm) + _BREAK_ 合并"]
    ROUTE -- "client 包含 amcfy" --> SA["buildAmcfyLyricsList<br/>ELRC (mm:ss.xx) + cueLine + 同时间戳交错"]
    ROUTE -- "其他 v1 客户端" --> SV1["buildBilingualV1LyricsList<br/>纯文本同时间戳双行交错"]

    SF --> C1B["Feishin 外挂歌词路径"]
    SA --> C2["箭头音乐 Amcfy Music<br/>双语逐字高亮"]
    SV1 --> C3["DS Cloud / 常规 Subsonic v1 客户端"]
    SV2 --> C4["标准 OpenSubsonic v2 客户端"]
```

### 核心实现

* **LRC/ELRC 双语解析重构（`model/lyrics_lrc.go`、`model/lyrics_parse.go`）**
  * 支持无时间戳续行翻译与同时间戳双行翻译两种格式，分离出独立的 `translation` 轨并保留逐字 `cue`。
  * 将翻译行组装与收尾排序逻辑拆分为 `appendTranslationLines` 和 `finalizeLRC`，降低函数圈复杂度并保持行为一致。
* **Feishin 原生接口适配（`server/nativeapi/songs.go`、`native_api.go`、`queue.go`）**
  * 在受保护路由挂载 `feishinClientMiddleware`，将 `/song` 仓库包装为 `newSongRepository(api.ds)`，并在 `getQueue` 返回播放队列时同步执行歌词转换。
  * 仅在 `User-Agent` 命中 `feishin` 时将内部 `cue` 还原为 `<mm:ss.mmm>` 写回 `line[].value`，并优先合并中文 `translation` 轨；普通无逐字且无翻译歌词直接跳过转换。
* **Subsonic 多端精准分流（`server/subsonic/lyrics.go`）**
  * `buildLyricsListForClient` 在未携带 `enhanced=true` 时，分别路由至 `buildFeishinLyricsList`、`buildAmcfyLyricsList` 与 `buildBilingualV1LyricsList`。
  * 新增 `buildAmcfyLyricsList`、`formatELRCTimestamp2` 与 `formatLineAsELRCWith`，在保持同时间戳双行交错的基础上同时输出 2 位小数 ELRC（`<mm:ss.xx>`）与 `cueLine`，兼容箭头音乐的请求习惯。
  * `buildFeishinLyricsList` 补齐同时间戳连续行的 `_BREAK_` 合并，覆盖外挂歌词文件回退场景。

---

## 二、视频直出、空间音频渲染与实时 fMP4 流分发

### 决策与流媒体分发流程

```mermaid
flowchart TD
    REQ["播放流请求<br/>decider.MakeDecision / mediaStreamer.NewStream"] --> VCHK{"MediaType == video 或<br/>视频容器后缀 (mp4/mov/mkv 等)?"}
    VCHK -- "是" --> PROBE["ProbeMedia 探测并写入 videoProbeCache<br/>区分真视频与纯音频容器"]
    PROBE --> HASVID{"是否存在 VideoCodec?"}
    HASVID -- "是，真视频" --> RAW_V["强制 CanDirectPlay = true / format = raw<br/>os.Open 直接支持完整 Seek 与 206 Range"]

    VCHK -- "否" --> ACODEC["确定音频真实 Codec<br/>优先使用 ProbeData / 探测结果"]
    HASVID -- "否，纯音频容器" --> ACODEC

    ACODEC --> SPCHK{"是否为空间音频 Codec<br/>如 EAC-3 JOC / AC-4?"}
    SPCHK -- "是" --> MPVCHK{"空间音频 MPV 渲染器是否可用?"}
    MPVCHK -- "否" --> RAW_SP["强制 CanDirectPlay = true / format = raw<br/>原始码流透传"]
    MPVCHK -- "是" --> CLIENTCHK{"是否为原生空间音频客户端<br/>Client / UA 含 feishin 或 mpv?"}
    CLIENTCHK -- "是" --> RAW_SP
    CLIENTCHK -- "否，如 WebUI / 移动端" --> SP_TR["自动转码为双耳 2ch · 48kHz AAC-in-fMP4<br/>输出格式 m4a (audio/mp4)<br/>缓存键纳入 Output/Engine/Mode/Dialogue/HRTF"]

    SP_TR --> LIFE["空间音频生命周期管理<br/>activeSpatial 引用计数 + 2s 空闲宽限期<br/>自动清理他曲空闲任务并限制单用户并发"]
    LIFE --> FMP4["Stream.Serve 实时 fMP4 分发<br/>HEAD 返回预估长度 · Range 走 serveLiveFMP4Range<br/>尾部 <=256B 探针零填充秒回 · 尾部补 MP4 free Box"]

    SPCHK -- "否，常规音频" --> NORM{"常规直出或转码决策"}
    NORM -- "raw 直出" --> RAW_A["os.Open 直接透传"]
    NORM -- "转码" --> MAT{"非空间音频 AAC 且<br/>时长 <= 1800s 且不可 Seek?"}
    MAT -- "是" --> TMP["materializeSeekableStream<br/>落盘临时文件支持 http.ServeContent 完整 Seek"]
    MAT -- "否" --> PIPE["常规流式分块 Flush 输出"]
```

### 核心实现

* **视频容器识别与直出保护（`core/stream/decider.go`、`core/stream/media_streamer.go`）**
  * 新增 `isVideoContainerSuffix`（覆盖 `mp4`、`m4v`、`mov`、`mkv`、`webm`、`avi`、`flv`、`wmv`、`ts`、`m2ts`、`mpg`、`mpeg`、`ogv`）及基于 `mf.ID + UpdatedAt` 的 `videoProbeCache` 缓存。
  * 通过 `ProbeMedia` 精准区分真视频文件与纯音频 `.mp4` 容器：真视频在 `MakeDecision` 和 `NewStream` 中均强制直出（`raw`），纯音频容器则提取真实音频编码进入后续音频决策。
* **空间音频客户端分流与双耳渲染（`core/stream/decider.go`、`core/stream/media_streamer.go`）**
  * 空间音频 MPV 不可用时，所有空间音频编码直接放行 `raw` 直出；可用时，通过 `isNativeSpatialClient` 识别 `feishin` 与 `mpv` 客户端保持原始流直出，其余客户端即便请求 `raw` 也会自动转为 2 声道 48kHz 双耳渲染的 `m4a`（`audio/mp4`）流。
  * `computeTranscodedStream` 与 `computeBitrate` 针对空间音频转 AAC 固定双声道 48kHz，并按无损源逻辑套用目标码率上限。
  * 转码缓存键 `streamJob.Key()` 纳入 `SpatialOutput`、`SpatialEngine`、`SpatialMode`、`SpatialDialogueEnhancement` 与 `SpatialHRTF` 文件名，确保切换渲染参数或 HRTF 文件后不命中旧缓存。
* **空间音频任务复用与实时 fMP4 HTTP Range 支持（`core/stream/media_streamer.go`）**
  * 引入 `activeSpatial` 引用计数与 2 秒空闲宽限期（`spatialIdleCancelGrace`），避免客户端在分段 Range 重连间隙提前终止后台转码；同时通过 `cancelIdleOtherSpatial` 及时回收切换曲目后的残留任务并限制单用户活跃空间音频转码数。
  * 非 Seekable 的实时 `m4a`（fMP4）流支持 `HEAD` 返回预估大小（`estimatedFMP4Size`）和 `206 Partial Content` 单段 Range 请求（`serveLiveFMP4Range`）：对文件尾 256 字节内的元数据探针直接返回零填充避免卡死，正文中每块实时 `Flush()` 并禁用代理缓冲（`X-Accel-Buffering: no`），不足预估长度时自动补齐合法 MP4 `free` Box（`writeMP4FreePadding`）。
  * 对时长 30 分钟以内（`<= 1800s`）的普通非 Seekable AAC 转码流，通过 `materializeSeekableStream` 写入临时文件以提供完整 `http.ServeContent` 拖动与 Range 支持，关闭时自动清理。

---

## 三、内嵌封面优先级与视频封面模糊填充

### 封面解析与方图生成流程

```mermaid
flowchart TD
    REQ["封面请求<br/>Subsonic / Native / Jellyfin API"] --> PARSE["parseArtworkID<br/>解析实体类型"]

    PARSE -- "专辑 al-*" --> ALB["resolveAlbum<br/>按 CoverArtPriority 依次查找"]
    ALB --> ALB_DIR{"目录图片<br/>cover.* / folder.* / front.*"}
    ALB_DIR -- "命中" --> RET_ALB["返回专辑目录封面"]
    ALB_DIR -- "未命中" --> ALB_EMB{"embedded<br/>首曲内嵌图或视频回退路径"}
    ALB_EMB -- "命中" --> RET_ALB
    ALB_EMB -- "未命中" --> ALB_EXT{"external 外部刮削<br/>虚拟专辑 *MV视频* 自动跳过"}
    ALB_EXT --> RET_ALB

    PARSE -- "曲目 / 视频 mf-*" --> MF_CHK{"mf.IsVideo() 为真<br/>或 HasCoverArt 且 EnableMediaFileCoverArt=true?"}
    MF_CHK -- "否" --> FALLBACK["回退 DiscCoverArtID -> AlbumCoverArtID"]
    FALLBACK --> ALB

    MF_CHK -- "是" --> CACHE{"item_artwork 是否命中有效 Hash?"}
    CACHE -- "命中" --> RET_MF["直接返回缓存图"]
    CACHE -- "未命中 / 失效" --> EXTRACT["provisionalEmbedded / resolveMediaFile<br/>实时提取并入队缓存"]

    EXTRACT --> ISVID{"是否为视频文件<br/>model.IsVideoFile?"}
    ISVID -- "音频" --> AUD_EXT["fromTag -> fromFFmpegTag<br/>读取曲目自身内嵌封面"]
    AUD_EXT --> RET_AUD["返回曲目内嵌封面<br/>提取失败则回退碟片/专辑封面"]

    ISVID -- "视频" --> VID_EXT["fromFFmpegTag -> fromFFmpegVideoFrame<br/>优先内嵌封面，缺失则截取视频帧"]
    VID_EXT --> PAD{"padNonSquareWithBlur<br/>宽高差是否在 2% 容差内?"}
    PAD -- "是，已接近 1:1" --> RET_VID["原样字节直出，免重编码"]
    PAD -- "否，如 16:9 横图" --> BLUR["180x180 下采样 -> 3-pass Box Blur (r=5)<br/>-> 双线性上采样铺底 -> 原图居中叠加<br/>-> 输出 Quality 92 1:1 JPEG"]
    BLUR --> RET_VID
```

### 核心实现

* **全曲目内嵌封面优先（`model/mediafile.go`、`core/artwork/artwork.go`、`resolve.go`、`conf/configuration.go`）**
  * 源码默认开启 `EnableMediaFileCoverArt = true`，不依赖 `Compilation` 标签：只要曲目包含内嵌封面（`HasCoverArt == true`），`MediaFile.CoverArtID()` 即返回单曲 `mf-*` 标识，曲目列表优先显示每首歌自己的内嵌封面，提取失败或无内嵌封面时回退至碟片/专辑封面；专辑卡片（`al-*`）仍保持优先读取目录 `cover.*`。
  * 视频曲目（`mf.IsVideo()`）不受 `EnableMediaFileCoverArt` 开关限制，始终优先解析自身封面；`MediaFiles.ToAlbum()` 在专辑无音频内嵌封面时自动回退至视频路径。
* **纯 Go 视频封面 1:1 模糊填充（`core/artwork/blur_pad.go`、`core/artwork/resolve.go`）**
  * 视频封面按 `fromFFmpegTag` → `fromFFmpegVideoFrame` 顺序提取，随后经过 `padNonSquareWithBlur` 处理：接近正方形（宽高差 `<= 2%`）直接透传原字节，非方图则以 3 轮均值模糊（近似高斯模糊）背景填充为 1:1 正方形画布并将原图无裁切居中叠加。
  * `resolveAlbum` 识别虚拟视频专辑 `*MV视频*`（`model.MVVirtualAlbumName`），跳过外部刮削防止误配封面。

---

## 四、改动文件清单

| 文件路径 | 变更类型 | 说明 |
| :--- | :--- | :--- |
| `server/nativeapi/songs.go` | 新增 | `feishinClientMiddleware`、`songRepository` 与 Feishin 原生歌词 ELRC 还原及翻译交错 |
| `server/nativeapi/native_api.go` | 修改 | 挂载 Feishin 中间件并接入自定义 `/song` 仓库 |
| `server/nativeapi/queue.go` | 修改 | 播放队列接口同步执行 Feishin 歌词格式转换 |
| `server/subsonic/lyrics.go` | 修改 | Subsonic 歌词客户端分流，新增箭头音乐 `buildAmcfyLyricsList` 与 2 位小数 ELRC 输出，优化 Feishin `_BREAK_` 合并 |
| `model/lyrics_lrc.go` / `model/lyrics_parse.go` | 修改 | 增强双语逐字 LRC 解析并拆分辅助函数降低复杂度 |
| `core/stream/decider.go` | 修改 | 视频容器探测缓存与直出决策、空间音频客户端直出与双耳转码（2ch/48kHz）码率策略 |
| `core/stream/media_streamer.go` | 修改 | 视频直出、空间音频客户端分流与生命周期/并发控制、实时 fMP4 HTTP Range 与 `free` Box 填充、短时 AAC 落盘支持 Seek |
| `core/artwork/blur_pad.go` | 新增 | 纯 Go 非方图视频封面高斯模糊 1:1 方图填充 |
| `core/artwork/resolve.go` / `artwork.go` | 修改 | 视频内嵌图/视频帧回退与模糊填充、虚拟 MV 专辑跳过外部刮削、单曲内嵌封面解析与回退 |
| `model/mediafile.go` | 修改 | 视频媒体类型、虚拟专辑名定义及视频/单曲封面 ID 解析与专辑回退 |
| `core/ffmpeg/ffmpeg.go`、`scanner/phase_1_folders.go`、`server/subsonic/media_retrieval.go` | 修改 | 视频帧与媒体探测、扫描目录/标题清理及 Subsonic 视频流检索支持 |
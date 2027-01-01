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

# Navidrome 0.65 定制版修改说明（`v0.65`）

本分支基于 Navidrome 0.65 定制，在不修改第三方客户端源码、保持官方 WebUI 与原有协议兼容的前提下，重点增强了**跨端双语逐字歌词**、**视频直出与空间音频（AC-3 JOC / AC-4 A-JOC / AC-4 IMS）后台 `mpv` 实时解码渲染与流式分发**，以及**全曲目内嵌封面优先与视频封面高斯模糊方图填充**能力。</br></br>配套空间音频解码器 `mpv`：https://github.com/sky8282/mpv-openJOC

## 核心改动一览

| 模块 | 解决的问题 | 关键实现 |
| :--- | :--- | :--- |
| **跨端双语逐字歌词** | Feishin 读取原生 `/api/song` 缺少逐字时间标签；箭头音乐（Amcfy Music）请求 `/rest/getLyricsBySongId` 不带 `enhanced=true` 退化为逐行 | 原生 API 针对 Feishin 拦截还原 3 位毫秒 ELRC 并交错翻译轨；Subsonic 新增 `amcfy` 分支输出 2 位厘秒 ELRC 与 `cueLine`；保留 DS Cloud 与标准 OpenSubsonic v2 行为 |
| **视频直出与空间音频后台 `mpv` 转码** | 视频文件易被误判转码；纯音频 `.mp4` 容器与真视频难以区分；常规 FFmpeg 与 Web/移动端客户端无法完整解码渲染 AC-3 JOC、AC-4 A-JOC、AC-4 IMS，且未缓存时拖动进度条需从 `00:00` 从头等待渲染 | 缓存容器探测结果，真视频强制 `raw` 直出；原生客户端（Feishin / mpv）直出空间音频原始码流；非原生客户端由后台 `mpv-openJOC` 实时解码并双耳渲染为 2ch/48kHz 定长步长 `sidx` fMP4（`audio/mp4`），支持按需 `--hr-seek=yes` 进度条起渲与分片位图原位稀疏落盘缓存（撞已缓存分片自动停机、全曲凑齐直接 `http.ServeContent` 读盘）、`206` Range、尾部探针秒回与进程复用；30 分钟内普通 AAC 转码落盘支持完整 Seek |
| **内嵌封面优先与视频方图填充** | 合集或单曲列表未能优先展示曲目自身内嵌封面；16:9 等非方图视频封面在方图 UI 中被裁切或拉伸 | 默认开启 `EnableMediaFileCoverArt = true` 使所有带内嵌封面的曲目优先返回自身 `mf-*` 封面，专辑仍优先目录图；视频封面缺失时回退抽取视频帧，并通过纯 Go 高斯模糊算法填充为 1:1 方图 |

---

## 容器安装与使用指南

本定制版容器镜像基于 **Debian Trixie** 构建，原生提供 **`linux/amd64`** 与 **`linux/arm64`** 双架构，已内置 **`mpv-openJOC`**（`/usr/local/bin/mpv`）、全套 **HRTF 空间音频模型文件**（`/usr/local/bin/hrtf/`）及 **`ffmpeg` / `ffprobe`**，开箱即支持 AC-3 JOC、AC-4 A-JOC、AC-4 IMS 后台实时双耳渲染与 MV 直出。

### 1. 拉取镜像

支持 GitHub Container Registry（GHCR）与 Docker Hub 两个镜像源，二选一即可：

```bash
# GHCR
docker pull ghcr.io/sky8282/navidrome:latest

# Docker Hub
docker pull sky8282/navidrome:latest
```

### 2. Docker Compose 部署（推荐）

创建 `docker-compose.yml`（请将 `/path/to/data` 与 `/path/to/music` 替换为宿主机实际目录；如需使用 Docker Hub，将 `image` 改为 `sky8282/navidrome:latest`）：

```yaml
services:
  navidrome:
    image: ghcr.io/sky8282/navidrome:latest
    container_name: navidrome
    restart: unless-stopped
    ports:
      - "4533:4533"
    environment:
      TZ: Asia/Shanghai
      ND_PORT: 4533
      ND_MUSICFOLDER: /music
      ND_DATAFOLDER: /data
      ND_CONFIGFILE: /data/navidrome.toml
      ND_LOGLEVEL: info
      ND_TRANSCODINGCACHESIZE: 2GB
      ND_MPVPATH: /usr/local/bin/mpv
      ND_TRANSCODING_ENABLECANCELLATION: "true"
      ND_TRANSCODING_SPATIALENABLED: "true"
      ND_TRANSCODING_SPATIALOUTPUT: binaural
      ND_TRANSCODING_SPATIALENGINE: auto
      ND_TRANSCODING_SPATIALMODE: mid
      ND_TRANSCODING_SPATIALHRTF: /usr/local/bin/hrtf/D2.jochrtf
      ND_TRANSCODING_SPATIALDIALOGUEENHANCEMENT: 0
      ND_TRANSCODING_SPATIALWORKERS: 1
      ND_TRANSCODING_SPATIALMPVARGS: "--ad-joc-output=binaural,--ad-joc-engine=legacy,--ad-joc-head-track=fixed,--ad-joc-gain-db=6,--ad-joc-rotate-dps=-30,--ad-ac4-output=binaural,--ad-ac4-engine=legacy,--ad-ac4-head-track=fixed,--ad-ac4-gain-db=6,--ad-ac4-rotate-dps=-30"
    volumes:
      - /path/to/data:/data
      - /path/to/music:/music:ro
```

启动容器：

```bash
docker compose up -d
```

### 3. Docker CLI 快速启动

```bash
docker run -d \
  --name navidrome \
  --restart unless-stopped \
  -p 4533:4533 \
  -e TZ=Asia/Shanghai \
  -e ND_TRANSCODINGCACHESIZE=2GB \
  -e ND_MPVPATH=/usr/local/bin/mpv \
  -e ND_TRANSCODING_ENABLECANCELLATION=true \
  -e ND_TRANSCODING_SPATIALENABLED=true \
  -e ND_TRANSCODING_SPATIALOUTPUT=binaural \
  -e ND_TRANSCODING_SPATIALENGINE=auto \
  -e ND_TRANSCODING_SPATIALMODE=mid \
  -e ND_TRANSCODING_SPATIALHRTF=/usr/local/bin/hrtf/D2.jochrtf \
  -e ND_TRANSCODING_SPATIALDIALOGUEENHANCEMENT=0 \
  -e ND_TRANSCODING_SPATIALWORKERS=1 \
  -e ND_TRANSCODING_SPATIALMPVARGS="--ad-joc-output=binaural,--ad-joc-engine=legacy,--ad-joc-head-track=fixed,--ad-joc-gain-db=6,--ad-joc-rotate-dps=-30,--ad-ac4-output=binaural,--ad-ac4-engine=legacy,--ad-ac4-head-track=fixed,--ad-ac4-gain-db=6,--ad-ac4-rotate-dps=-30" \
  -v /path/to/data:/data \
  -v /path/to/music:/music:ro \
  ghcr.io/sky8282/navidrome:latest
```

### 4. 配置文件与空间音频参数说明

镜像已通过 `Dockerfile` 预置全套空间音频 `ENV` 环境变量，在飞牛、群晖、Portainer 等 Docker 管理界面创建容器时会自动带出，可直接修改并重启生效；首次启动若 `/data/navidrome.toml` 不存在，容器也会自动释放默认配置模板：

```toml
MPVPath = "/usr/local/bin/mpv"
TranscodingCacheSize = "2GB"
EnableMediaFileCoverArt = true

Transcoding.EnableCancellation = true
Transcoding.SpatialEnabled = true
Transcoding.SpatialOutput = "binaural"
Transcoding.SpatialEngine = "auto"
Transcoding.SpatialMode = "mid"
Transcoding.SpatialHRTF = "/usr/local/bin/hrtf/D2.jochrtf"
Transcoding.SpatialDialogueEnhancement = 0
Transcoding.SpatialWorkers = 1
Transcoding.SpatialMPVArgs = "--ad-joc-output=binaural,--ad-joc-engine=legacy,--ad-joc-head-track=fixed,--ad-joc-gain-db=6,--ad-joc-rotate-dps=-30,--ad-ac4-output=binaural,--ad-ac4-engine=legacy,--ad-ac4-head-track=fixed,--ad-ac4-gain-db=6,--ad-ac4-rotate-dps=-30"
```

| 配置项（`navidrome.toml`） | 对应环境变量 | 说明 |
| :--- | :--- | :--- |
| `MPVPath` | `ND_MPVPATH` | 容器内 `mpv-openJOC` 路径，固定为 `/usr/local/bin/mpv` |
| `Transcoding.EnableCancellation` | `ND_TRANSCODING_ENABLECANCELLATION` | 切歌或断开连接时自动取消空闲转码任务，建议开启（`true`） |
| `Transcoding.SpatialEnabled` | `ND_TRANSCODING_SPATIALENABLED` | 开启后台空间音频解码与双耳渲染（`true`） |
| `Transcoding.SpatialOutput` | `ND_TRANSCODING_SPATIALOUTPUT` | 空间音频输出模式，浏览器/移动端推荐使用 `binaural` |
| `Transcoding.SpatialEngine` | `ND_TRANSCODING_SPATIALENGINE` | 解码渲染引擎，可选 `auto` / `openjoc` / `legacy` |
| `Transcoding.SpatialMode` | `ND_TRANSCODING_SPATIALMODE` | 空间混响/房间模式，如 `mid` |
| `Transcoding.SpatialHRTF` | `ND_TRANSCODING_SPATIALHRTF` | HRTF 文件**绝对路径**（容器工作目录为 `/app`，不可仅写相对路径 `hrtf/D2.jochrtf`；推荐 `/usr/local/bin/hrtf/D2.jochrtf`） |
| `Transcoding.SpatialDialogueEnhancement` | `ND_TRANSCODING_SPATIALDIALOGUEENHANCEMENT` | 对白增强级别（`0`–`12`），默认 `0` |
| `Transcoding.SpatialWorkers` | `ND_TRANSCODING_SPATIALWORKERS` | 空间音频并行 `mpv` 进程数，默认 `1`（视宿主机 CPU 性能按需调高） |
| `Transcoding.SpatialMPVArgs` | `ND_TRANSCODING_SPATIALMPVARGS` | 额外透传给 `mpv` 的逗号分隔参数（如增益、固定头部追踪、声场旋转等） |
| `TranscodingCacheSize` | `ND_TRANSCODINGCACHESIZE` | 转码与空间音频分片缓存上限，建议至少 `1GB`–`2GB` |

* **配置优先级与清空提示**：`ND_*` 环境变量优先级高于 `navidrome.toml`，在 Docker 界面改为任意非空值并重启容器即可直接覆盖生效；若希望**彻底清空**默认 `SpatialMPVArgs`，除了清空环境变量外，还需同步将 `/data/navidrome.toml` 中的 `Transcoding.SpatialMPVArgs` 改为 `""` 或注释掉（空环境变量会回退读取 `.toml`）。
* **镜像内置 HRTF 文件（`/usr/local/bin/hrtf/`）**：包含 `D1.jochrtf`、`D2.jochrtf`、`H3.jochrtf`–`H20.jochrtf`、`HRIR_SONICOM_48000.sofa` 与 `layout_64ch.json`，可直接按听感切换；如需使用自定义 `.jochrtf` / `.sofa`，可放入 `/data/` 并指向 `/data/你的文件.jochrtf`。
* **缓存自动隔离**：修改上述任意空间音频参数后，转码缓存键会自动变更，无需手动清空 `<CacheFolder>/transcoding/spatial`。
* **文件权限提示**：如宿主机音乐目录权限较严格，请确保容器进程对 `/music` 具备读取权限，对 `/data` 具备读写权限。

### 5. 部署校验

启动后执行以下命令，确认 `mpv-openJOC`、OpenJOC/AC-4 参数与内置 HRTF 目录均已就绪：

```bash
docker exec navidrome sh -c '
which mpv ffmpeg ffprobe
/usr/local/bin/mpv --version | head -n 2
/usr/local/bin/mpv --list-options | grep -E "ad-joc|ad-ac4" | head -n 8
ls -la /usr/local/bin/hrtf
'
```

看到 `mpv v0.41.0`、`--ad-ac4-*` / `--ad-joc-*` 参数列表及 `.jochrtf` 文件清单即表示容器环境完全正常。

### 6. 客户端使用指南

* **浏览器 WebUI / 移动端（iOS / Android）**：打开 `http://<服务器IP>:4533` 创建管理员账号并等待首次扫描完成即可播放。播放 AC-3 JOC / AC-4 A-JOC / AC-4 IMS 时后台自动调用 `mpv-openJOC` 实时双耳渲染为 2ch/48kHz fMP4 并支持任意拖动进度条；MV 视频强制 `raw` 直出。
* **Feishin 桌面端 / mpv 原生客户端**：直接连接 `http://<服务器IP>:4533`，服务端会自动识别并透传空间音频原始码流供客户端本地渲染与 3D 声场可视化，同时自动返回双语逐字 ELRC 歌词。
* **箭头音乐（Amcfy Music）/ DS Cloud 等 Subsonic 客户端**：正常填写服务器地址与账号即可自动匹配对应协议的双语歌词与封面展示。
* **独立运行提醒**：本定制镜像已内置完整空间音频转码引擎，直接访问 `4533` 即可使用，无需再叠加外部空间音频反代。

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

## 二、视频直出、空间音频后台 `mpv` 转码与实时 fMP4 流分发

### 支持的空间音频格式说明

常规 FFmpeg 无法解析 AC-3 JOC 的空间对象元数据（仅会退化为普通 5.1 声道），也无法原生解码 AC-4 码流。本分支通过集成定制版 [`mpv-openJOC`](https://github.com/sky8282/mpv-openJOC) 作为后台空间音频解码与渲染引擎，统一支持以下三类主流空间音频格式：

| 格式 | 全称与技术特征 | 原生客户端（Feishin / mpv） | 非原生客户端（WebUI / 移动端） |
| :--- | :--- | :--- | :--- |
| **AC-3 JOC**（E-AC-3 JOC） | Dolby Digital Plus + Joint Object Coding（杜比全景声流媒体主流格式，由 5.1 声道床轨 + JOC 空间对象元数据组成） | `raw` 原始码流直出，由客户端本地解码、空间渲染与 3D 可视化 | 后台调用 `mpv-openJOC` 完整解码空间对象并双耳渲染为 2ch/48kHz 实时 fMP4（`m4a`） |
| **AC-4 A-JOC** | Dolby AC-4 Advanced Joint Object Coding（新一代杜比空间音频，含床轨与对象级空间渲染信息） | `raw` 原始码流直出，由客户端本地解码、空间渲染与 3D 可视化 | 后台调用 `mpv-openJOC` 完整解码空间对象并双耳渲染为 2ch/48kHz 实时 fMP4（`m4a`） |
| **AC-4 IMS** | Dolby AC-4 Immersive Stereo（面向耳机场景的沉浸式双声道呈现，码流内自带空间化/双耳化沉浸声场） | `raw` 原始码流直出，由客户端本地解码输出 | 后台调用 `mpv-openJOC` 正确解码沉浸式双声道并实时封装为 2ch/48kHz fMP4（`m4a`） |

### 决策与后台 `mpv` 转码流分发流程

```mermaid
flowchart TD
    REQ["播放流请求<br/>decider.MakeDecision / mediaStreamer.NewStream"] --> VCHK{"MediaType == video 或<br/>视频容器后缀 (mp4/mov/mkv 等)?"}
    VCHK -- "是" --> PROBE["ProbeMedia 探测并写入 videoProbeCache<br/>区分真视频与纯音频容器"]
    PROBE --> HASVID{"是否存在 VideoCodec?"}
    HASVID -- "是，真视频" --> RAW_V["强制 CanDirectPlay = true / format = raw<br/>os.Open 直接支持完整 Seek 与 206 Range"]

    VCHK -- "否" --> ACODEC["确定音频真实 Codec<br/>优先使用 ProbeData / 探测结果"]
    HASVID -- "否，纯音频容器" --> ACODEC

    ACODEC --> SPCHK{"是否为空间音频 Codec<br/>AC-3 JOC / AC-4 A-JOC / AC-4 IMS?"}
    SPCHK -- "是" --> MPVCHK{"后台空间音频 mpv (mpv-openJOC) 是否可用?"}
    MPVCHK -- "否" --> RAW_SP["强制 CanDirectPlay = true / format = raw<br/>原始码流透传"]
    MPVCHK -- "是" --> CLIENTCHK{"是否为原生空间音频客户端<br/>Client / UA 含 feishin 或 mpv?"}
    CLIENTCHK -- "是" --> RAW_SP
    CLIENTCHK -- "否，如 WebUI / 移动端" --> SP_TR["后台启动 mpv-openJOC 实时解码与渲染<br/>按 SpatialOutput / Engine / Mode / Dialogue / HRTF<br/>输出 2ch · 48kHz 双耳 PCM -> AAC-in-fMP4 (m4a)"]

    SP_TR --> LIFE["定长 fMP4 分片原位缓存与生产者调度<br/>稀疏 .m4a + .meta 位图 · 按需 --hr-seek=yes + 0.256s 预热<br/>重写 moof mfhd/tfdt · 撞已缓存分片自动停机 · 2s 空闲宽限 · LRU 驱逐"]
    LIFE --> FMP4["Stream.Serve fMP4 分发<br/>已封盘完整缓存 -> http.ServeContent 直接读盘<br/>部分缓存 -> serveSpatialSegRange / Full · 尾部 <=256B 零填充 · free Box 补齐"]

    SPCHK -- "否，常规音频" --> NORM{"常规直出或转码决策"}
    NORM -- "raw 直出" --> RAW_A["os.Open 直接透传"]
    NORM -- "转码" --> MAT{"非空间音频 AAC 且<br/>时长 <= 1800s 且不可 Seek?"}
    MAT -- "是" --> TMP["materializeSeekableStream<br/>落盘临时文件支持 http.ServeContent 完整 Seek"]
    MAT -- "否" --> PIPE["常规流式分块 Flush 输出"]
```

### 核心实现

* **视频容器识别与直出保护（`core/stream/decider.go`、`core/stream/media_streamer.go`）**
  * 新增 `isVideoContainerSuffix`（覆盖 `mp4`、`m4v`、`mov`、`mkv`、`webm`、`avi`、`flv`、`wmv`、`ts`、`m2ts`、`mpg`、`mpeg`、`ogv`）及基于 `mf.ID + UpdatedAt` 的 `videoProbeCache` 缓存。
  * 通过 `ProbeMedia` 精准区分真视频文件与纯音频 `.mp4` 容器：真视频在 `MakeDecision` 和 `NewStream` 中均强制直出（`raw`），纯音频 `.mp4`/`.m4a` 容器则提取真实音频编码（如 `eac3` / `ac4`）进入后续空间音频或常规决策。
* **后台 `mpv`（`mpv-openJOC`）空间音频转码与客户端分流（`core/stream/decider.go`、`core/stream/media_streamer.go`、`core/ffmpeg/ffmpeg.go`）**
  * **双路径智能分流与 WebUI 决策优先**：当服务端未配置或未检测到 `mpv-openJOC` 时，所有 AC-3 JOC、AC-4 A-JOC、AC-4 IMS 曲目自动回退 `raw` 直出；当 `mpv-openJOC` 可用时，通过 `isNativeSpatialClient` 识别具备原生空间音频解码能力的客户端（`feishin`、`mpv`）直接透传原始码流；针对 WebUI 等调用 `/rest/getTranscodeDecision` 的客户端，`MakeDecision` 对空间音频优先匹配 `aac` 转码配置（缺失时自动合成 `mp4/aac` 回退配置），避免命中排在前面的 `opus` 导致落入普通 FFmpeg（AC-3 退化、AC-4 无法播放）；同时在 `NewStream` 中对所有非原生客户端的空间音频请求（无论传入 `raw` 还是 `opus`/`mp3` 等非 `aac` 格式）统一兜底切换至后台 `mpv` 的 AAC/fMP4 空间转码管线。
  * **后台 `mpv` 解码渲染管线**：由后台 `mpv-openJOC` 负责读取源文件并解码 AC-3 JOC、AC-4 A-JOC 与 AC-4 IMS 码流，结合服务端配置的渲染参数实时渲染为 2 声道 48kHz 双耳/沉浸式音频，再编码封装为流式 AAC-in-fMP4（`m4a`，`Content-Type: audio/mp4`），让浏览器与移动端播放器无需插件即可直接获得空间听感。
  * **渲染参数隔离与码率策略**：`computeTranscodedStream` 与 `computeBitrate` 将空间音频转码固定为 2ch / 48kHz 并按无损源规则应用目标码率上限；`streamJob.Key()` 将 `SpatialOutput`、`SpatialEngine`、`SpatialMode`、`SpatialDialogueEnhancement`、`SpatialHRTF`（自定义 HRTF 文件名或 `builtin`）与 `SpatialMPVArgs` 哈希全部编入转码缓存键，修改渲染模式、引擎、对白增强、HRTF 文件或自定义 `mpv` 参数后自动隔离缓存，避免命中旧转码结果。
* **定长 fMP4 进度条按需起渲、分片原位落盘缓存与生命周期控制（`core/stream/spatial_cache.go`、`core/stream/media_streamer.go`、`core/ffmpeg/ffmpeg.go`）**
  * **进度条按需起渲（告别从 `00:00` 重算）**：48kHz 空间音频 fMP4 采用固定头部长度（`ftyp + moov + sidx`）与定长分片步长（每 `moof+mdat+free` 分片固定 `49152` 采样 / `1.024s`）。未缓存时拖拉进度条可直接按字节偏移反算目标分片序号，拉起 `mpv --hr-seek=yes` 并附带 `0.256s` 预热丢弃（`skipBytesWriter`）消除拖拽落点爆音，同时通过 `newFMP4SeekPatcher` / `patchFMP4Moof` 重写每个 `moof` 的 `mfhd.sequence_number` 与 `tfdt.baseMediaDecodeTime`，与 `sidx` 时间轴严丝合缝对齐。
  * **分片位图原位稀疏落盘缓存**：`spatialSegCache` 在 `<CacheFolder>/transcoding/spatial` 下维护本地稀疏 `.m4a` 文件与 `.meta` 分片位图（重启服务可继续命中，按 `TranscodingCacheSize` 自动执行 LRU 磁盘驱逐）。无论顺播还是拖拽补洞，每产出一个分片即按偏移原位落盘；后续拖入已缓存区间直接微秒级读盘、零 `mpv` 唤醒；拖入空白区间补渲时，撞到已落盘分片即自动停机绝不重复算；全部分片凑齐后自动封盘，后续请求直接交由 `http.ServeContent` 零开销读盘。
  * **进程复用与防误杀**：保留多 reader 引用计数与 2 秒空闲宽限期（`spatialIdleCancelGrace`），短时 Range 重连直接复用运行中的后台 `mpv` 生产者且已落盘分片永不作废；切歌时通过 `cancelIdleOtherSpatial` 与 `spatialSegCache.cancelOthers` 及时回收他曲空闲任务并限制单用户活跃空间转码并发数，防止后台残留进程堆积。
  * **实时 fMP4 HTTP Range 回退与普通短时 AAC 完整 Seek**：针对非 48kHz、非零起始偏移或 Windows 场景，继续由 `serveLiveFMP4Range` 提供确定性预估长度（`estimatedFMP4Size`）、`HEAD` `Accept-Ranges: bytes`、文件尾 256 字节探针零填充秒回、`X-Accel-Buffering: no` 实时 `Flush()` 与 MP4 `free` Box 补齐（`writeMP4FreePadding`）；30 分钟以内（`<= 1800s`）的普通非空间音频 AAC 转码流通过 `materializeSeekableStream` 落盘临时文件交由 `http.ServeContent` 提供完整 Seek，关闭时自动清理。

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
| `core/stream/decider.go` | 修改 | 视频容器探测缓存与直出决策、空间音频客户端直出、WebUI 空间音频优先决策为 `aac`（含 `mp4/aac` 回退）以走后台 `mpv-openJOC`（2ch/48kHz）双耳转码与码率策略 |
| `core/stream/spatial_cache.go` | 新增 | 定长步长 fMP4 原位稀疏 `.m4a` + `.meta` 分片位图缓存、按需补洞 `mpv` 生产者调度（撞已缓存分片自动停机）、2 秒空闲回收与 LRU 磁盘驱逐 |
| `core/stream/media_streamer.go` | 修改 | 视频直出、空间音频客户端分流（原生客户端 `raw` 透传、非原生客户端 `raw` 及非 `aac` 请求统一兜底走 `mpv`）、接入 `spatialSegCache`（`serveSpatialSegRange` / `serveSpatialSegFull` 与完整缓存 `http.ServeContent` 直出）、实时 fMP4 HTTP Range 回退与 `free` Box 填充、短时 AAC 落盘支持 Seek |
| `core/artwork/blur_pad.go` | 新增 | 纯 Go 非方图视频封面高斯模糊 1:1 方图填充 |
| `core/artwork/resolve.go` / `artwork.go` | 修改 | 视频内嵌图/视频帧回退与模糊填充、虚拟 MV 专辑跳过外部刮削、单曲内嵌封面解析与回退 |
| `model/mediafile.go` | 修改 | 视频媒体类型、虚拟专辑名定义及视频/单曲封面 ID 解析与专辑回退 |
| `core/ffmpeg/ffmpeg.go`、`scanner/phase_1_folders.go`、`server/subsonic/media_retrieval.go` | 修改 | 空间音频编码识别（AC-3 JOC / AC-4 A-JOC / AC-4 IMS）、后台 `mpv-openJOC` 转码与定长 `sidx` fMP4 封装、`--hr-seek=yes` + `0.256s` 预热起渲及 `moof` `mfhd`/`tfdt` 时间轴重写、视频帧与媒体探测、扫描目录/标题清理及 Subsonic 视频流检索支持 |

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